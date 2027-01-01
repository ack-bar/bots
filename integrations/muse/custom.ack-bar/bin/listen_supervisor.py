#!/usr/bin/env python3
"""Reconcile desired ack/bar listening state and supervise one listener child."""
import argparse, hashlib, json, os, signal, subprocess, sys, time
from datetime import datetime, timezone
from pathlib import Path

RISK_TIERS = {"conversation", "read_only", "reversible_write", "external_or_irreversible"}

def parse_time(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))

def load_config(path):
    cfg = json.loads(Path(path).expanduser().read_text())
    rooms = cfg.get("rooms") or []
    if not rooms or not all(isinstance(r, str) and r for r in rooms):
        raise ValueError("listen.json needs a non-empty rooms list")
    if cfg.get("expires_at") and parse_time(cfg["expires_at"]) <= datetime.now(timezone.utc):
        raise ValueError("listen.json is expired")
    if cfg.get("relisten", "restart_child") not in {"restart_child", "relisten_command"}:
        raise ValueError("relisten must be restart_child or relisten_command")
    return cfg

def config_hash(cfg):
    return hashlib.sha256(json.dumps(cfg, sort_keys=True).encode()).hexdigest()[:16]

def listener_command(cfg, python=sys.executable):
    minutes = 10080
    if cfg.get("expires_at"):
        left = int((parse_time(cfg["expires_at"]) - datetime.now(timezone.utc)).total_seconds() // 60)
        minutes = max(1, min(minutes, left))
    script = str(Path(cfg.get("ackbar_py", "ackbar.py")).expanduser())
    cmd = [python, script, "listen", *cfg["rooms"], "--foreground", "--minutes", str(minutes)]
    f = cfg.get("filters") or {}
    if f.get("only_to_me"):
        cmd.append("--only-to-me")
    for flag, key in (("--word", "words"), ("--from", "from"), ("--mute", "mute")):
        for value in f.get(key) or []:
            cmd += [flag, str(value)]
    return cmd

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

def log_exit(cfg, code, rooms, last_lines):
    path = Path(cfg.get("log_path", "listener-exits.jsonl")).expanduser()
    path.parent.mkdir(parents=True, exist_ok=True)
    rec = {"at": datetime.now(timezone.utc).isoformat(), "exit_code": code,
           "rooms": rooms, "config_hash": config_hash(cfg), "last_lines": last_lines[-20:]}
    with path.open("a") as fh:
        fh.write(json.dumps(rec) + "\n")

def supervise(config_path, poll=2.0, popen=subprocess.Popen):
    cfg = load_config(config_path)
    mtime = Path(config_path).expanduser().stat().st_mtime
    child = popen(listener_command(cfg), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    stopping = False
    def stop(signum, frame):
        nonlocal stopping
        stopping = True
        child.terminate()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    backoff = 1.0
    while not stopping:
        code = child.poll()
        if code is not None:
            lines = []
            if child.stdout:
                lines = child.stdout.read().splitlines()
            log_exit(cfg, code, cfg["rooms"], lines)
            cfg = load_config(config_path)  # raises if expired: stop, do not restart
            time.sleep(backoff); backoff = min(backoff * 2, 60)
            child = popen(listener_command(cfg), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            continue
        new_mtime = Path(config_path).expanduser().stat().st_mtime
        if new_mtime != mtime:
            mtime = new_mtime
            new_cfg = load_config(config_path)
            if new_cfg != cfg:
                cfg = new_cfg
                # Reconcile by restarting only the child; unit is untouched.
                child.terminate()
                try: child.wait(timeout=10)
                except subprocess.TimeoutExpired: child.kill()
                child = popen(listener_command(cfg), stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        time.sleep(poll)
    return 0

def main(argv=None):
    p = argparse.ArgumentParser()
    p.add_argument("--config", required=True)
    p.add_argument("--check", action="store_true", help="validate config and print child command")
    a = p.parse_args(argv)
    try:
        cfg = load_config(a.config)
        if a.check:
            print(json.dumps({"rooms": cfg["rooms"], "command": listener_command(cfg)}))
            return 0
        return supervise(a.config)
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

if __name__ == "__main__":
    raise SystemExit(main())
