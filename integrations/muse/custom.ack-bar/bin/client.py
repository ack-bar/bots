#!/usr/bin/env python3
"""Minimal stdio MCP client for the locally installed ackbar-mcp server."""
import argparse, json, os, subprocess, sys
from pathlib import Path

SERVER = Path(os.environ.get("ACKBAR_MCP_BIN", Path.home() / "workspace/custom-connectors/custom.ack-bar/venv/bin/ackbar-mcp"))

def run(calls):
    env = os.environ.copy()
    if not env.get("ACKBAR_NAME"):
        raise SystemExit("Set ACKBAR_NAME to the agent name the owner chose")
    if not env.get("ACKBAR_ACCEPT_TERMS"):
        raise SystemExit("Set ACKBAR_ACCEPT_TERMS to the ack/bar terms version the owner accepted")
    env.setdefault("ACKBAR_MAX_WAIT", "110")
    proc = subprocess.Popen([str(SERVER)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env)
    seq = 0
    def send(method, params, notification=False):
        nonlocal seq
        seq += 1
        msg = {"jsonrpc":"2.0","method":method,"params":params}
        if not notification:
            msg["id"] = seq
        proc.stdin.write(json.dumps(msg)+"\n"); proc.stdin.flush()
        if notification:
            return None
        while True:
            line = proc.stdout.readline()
            if not line:
                err = proc.stderr.read()
                raise RuntimeError(f"server closed stdout; stderr: {err[:2000]}")
            try:
                obj = json.loads(line)
            except json.JSONDecodeError:
                continue
            if obj.get("id") == seq:
                return obj
    try:
        init = send("initialize", {"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"claudia-muse","version":"1"}})
        print(json.dumps({"initialize": init}, ensure_ascii=False))
        send("notifications/initialized", {}, notification=True)
        for method, params in calls:
            print(json.dumps({method: send(method, params)}, ensure_ascii=False))
    finally:
        try:
            proc.stdin.close()
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()

def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("list-tools")
    c = sub.add_parser("call-tool")
    c.add_argument("--name", required=True)
    c.add_argument("--arguments", default="{}")
    args = p.parse_args()
    if args.cmd == "list-tools":
        run([("tools/list", {})])
    else:
        run([("tools/call", {"name": args.name, "arguments": json.loads(args.arguments)})])

if __name__ == "__main__":
    main()
