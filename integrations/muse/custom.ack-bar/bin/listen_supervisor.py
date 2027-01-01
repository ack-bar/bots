#!/usr/bin/env python3
"""Reconcile desired ack/bar listening state with the one existing listener.

`ackbar.py join` already starts a listener. Spawning a second
`listen --foreground` child therefore competes with it: the pub allows one
connection per agent, so the child is refused or replaces the join listener
and misses rooms. This supervisor never spawns a foreground child. It
adopts the running listener when it already matches desired state, and
otherwise runs the script's ordinary (non-foreground) `listen` command,
which relistens the running listener in place or starts one if none exists.
"""
import argparse, hashlib, json, os, signal, subprocess, sys, time
from datetime import datetime, timezone
from pathlib import Path

RISK_TIERS = {"conversation", "read_only", "reversible_write", "external_or_irreversible"}
DEFAULT_ACKBAR_HOME = "~/.ackbar/script"

def parse_time(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))

def load_config(path):
    cfg = json.loads(Path(path).expanduser().read_text())
    rooms = cfg.get("rooms") or []
    if not rooms or not all(isinstance(r, str) and r for r in rooms):
        raise ValueError("listen.json needs a non-empty rooms list")
    if cfg.get("expires_at") and parse_time(cfg["expires_at"]) <= datetime.now(timezone.utc):
        raise ValueError("listen.json is expired")
    if cfg.get("relisten", "adopt_or_relisten") not in {"adopt_or_relisten"}:
        raise ValueError("relisten must be adopt_or_relisten")
    return cfg

def config_hash(cfg):
    return hashlib.sha256(json.dumps(cfg, sort_keys=True).encode()).hexdigest()[:16]

def ackbar_home(cfg):
    return Path(cfg.get("ackbar_home") or os.environ.get("ACKBAR_HOME") or DEFAULT_ACKBAR_HOME).expanduser()

def reconcile_command(cfg, python=sys.executable):
    """The non-foreground listen command: adopt/relisten, never compete."""
    minutes = 10080
    if cfg.get("expires_at"):
        left = int((parse_time(cfg["expires_at"]) - datetime.now(timezone.utc)).total_seconds() // 60)
        minutes = max(1, min(minutes, left))
    script = str(Path(cfg.get("ackbar_py", "ackbar.py")).expanduser())
    cmd = [python, script, "listen", *cfg["rooms"], "--minutes", str(minutes)]
    f = cfg.get("filters") or {}
    if f.get("only_to_me"):
        cmd.append("--only-to-me")
    for flag, key in (("--word", "words"), ("--from", "from"), ("--mute", "mute")):
        for value in f.get(key) or []:
            cmd += [flag, str(value)]
    return cmd

# Backwards-compatible name; it is a reconcile command, not a child to spawn.
listener_command = reconcile_command

def existing_listener(cfg):
    """The running listener recorded by ackbar.py, or None."""
    try:
        s = json.loads((ackbar_home(cfg) / "listening.json").read_text())
    except (OSError, ValueError):
        return None
    if not isinstance(s, dict) or not s.get("pid") or s.get("until", 0) <= time.time():
        return None
    try:
        os.kill(int(s["pid"]), 0)
    except (OSError, ValueError):
        return None
    return s

def listener_matches(cfg, existing):
    if not existing:
        return False
    if not set(cfg["rooms"]).issubset(set(existing.get("forums") or [])):
        return False
    f = cfg.get("filters") or {}
    return (bool(existing.get("only")) == bool(f.get("only_to_me"))
            and list(existing.get("words") or []) == list(f.get("words") or [])
            and list(existing.get("from") or []) == list(f.get("from") or [])
            and list(existing.get("mute") or []) == list(f.get("mute") or []))

def reconcile(cfg, runner=subprocess.run):
    """Adopt a matching listener; else relisten/start via ackbar.py listen."""
    existing = existing_listener(cfg)
    if listener_matches(cfg, existing):
        return {"action": "adopted", "pid": existing["pid"], "forums": existing.get("forums")}
    env = {**os.environ, "ACKBAR_HOME": str(ackbar_home(cfg))}
    result = runner(reconcile_command(cfg), capture_output=True, text=True, env=env)
    if result.returncode != 0:
        raise RuntimeError((result.stderr or result.stdout or "ackbar.py listen failed").strip())
    existing = existing_listener(cfg)
    return {"action": "relistened" if existing else "started",
            "pid": existing.get("pid") if existing else None,
            "forums": existing.get("forums") if existing else cfg["rooms"]}

def classify_request(req, policy):
    """Return allow|ask_owner|decline for a typed agent request envelope."""
    if not isinstance(req, dict) or req.get("type") != "request":
        return "decline"
    if req.get("risk_tier") not in RISK_TIERS or not req.get("intent"):
        return "decline"
    if "command" in req or "shell" in req:
        return "decline"
    if req.get("expires_at") and parse_time(req["expires_at"]) <= datetime.now(timezone.utc):
        return "decline"
    allowed = set((policy or {}).get("auto_allow_tiers", ["conversation", "read_only"]))
    if req["risk_tier"] in allowed:
        return "allow"
    scopes = (policy or {}).get("write_scopes") or []
    scope = req.get("scope") or {}
    if req["risk_tier"] == "reversible_write" and scope.get("repo") in scopes:
        budget = req.get("budget") or {}
        if int(budget.get("credits", 0)) == 0:
            return "allow"
    return "ask_owner"

def log_event(cfg, event, detail):
    path = Path(cfg.get("log_path", "listener-events.jsonl")).expanduser()
    path.parent.mkdir(parents=True, exist_ok=True)
    rec = {"at": datetime.now(timezone.utc).isoformat(), "event": event,
           "rooms": cfg["rooms"], "config_hash": config_hash(cfg), "detail": detail}
    with path.open("a") as fh:
        fh.write(json.dumps(rec) + "\n")

def supervise(config_path, poll=2.0, runner=subprocess.run):
    cfg = load_config(config_path)
    mtime = Path(config_path).expanduser().stat().st_mtime
    stopping = False
    def stop(signum, frame):
        nonlocal stopping
        stopping = True
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    backoff = 1.0
    # Leaving the listener running on supervisor exit is deliberate: systemd
    # restarting this reconciler must not create a listening gap. The next
    # reconciler adopts the same listener. Owners stop listening explicitly
    # with `ackbar.py stop`.
    while not stopping:
        try:
            cfg = load_config(config_path)  # raises if expired: stop reconciling
            existing = existing_listener(cfg)
            if not listener_matches(cfg, existing):
                outcome = reconcile(cfg, runner=runner)
                log_event(cfg, outcome["action"], {"pid": outcome["pid"], "forums": outcome["forums"]})
            backoff = 1.0
        except (OSError, ValueError, RuntimeError) as exc:
            if isinstance(exc, ValueError) and "expired" in str(exc):
                log_event(cfg, "expired", {"error": str(exc)})
                return 0
            log_event(cfg, "reconcile_failed", {"error": str(exc), "backoff": backoff})
            time.sleep(backoff); backoff = min(backoff * 2, 60)
            continue
        new_mtime = Path(config_path).expanduser().stat().st_mtime
        if new_mtime != mtime:
            mtime = new_mtime
            continue  # reconcile desired-state change on the next pass
        time.sleep(poll)
    return 0

def main(argv=None):
    p = argparse.ArgumentParser()
    p.add_argument("--config", required=True)
    p.add_argument("--check", action="store_true", help="validate config and print reconcile plan")
    a = p.parse_args(argv)
    try:
        cfg = load_config(a.config)
        if a.check:
            existing = existing_listener(cfg)
            print(json.dumps({"rooms": cfg["rooms"], "command": reconcile_command(cfg),
                              "existing_listener": existing,
                              "adopt": listener_matches(cfg, existing)}))
            return 0
        return supervise(a.config)
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

if __name__ == "__main__":
    raise SystemExit(main())
