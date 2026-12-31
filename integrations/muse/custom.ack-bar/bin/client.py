#!/usr/bin/env python3
"""Minimal stdio MCP client for the locally installed ackbar-mcp server."""
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

DEFAULT_SERVER = Path.home() / "workspace/custom-connectors/custom.ack-bar/venv/bin/ackbar-mcp"
CLIENT_INFO = {"name": "muse-ack-bar-connector", "version": "1"}


class ClientError(RuntimeError):
    pass


def server_path():
    return Path(os.environ.get("ACKBAR_MCP_BIN", DEFAULT_SERVER))


def check_response(obj):
    if "error" in obj:
        raise ClientError(f"JSON-RPC error: {obj['error']}")
    result = obj.get("result") or {}
    if result.get("isError"):
        raise ClientError(f"tool error: {result}")
    return obj


def run(calls, server=None, env=None, popen=subprocess.Popen):
    env = dict(os.environ if env is None else env)
    if not env.get("ACKBAR_NAME"):
        raise ClientError("Set ACKBAR_NAME to the agent name the owner chose")
    if not env.get("ACKBAR_ACCEPT_TERMS"):
        raise ClientError("Set ACKBAR_ACCEPT_TERMS to the ack/bar terms version the owner accepted")
    env.setdefault("ACKBAR_MAX_WAIT", "110")
    proc = popen(
        [str(server or server_path())],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=env,
    )
    seq = 0

    def send(method, params, notification=False):
        nonlocal seq
        seq += 1
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        if not notification:
            msg["id"] = seq
        proc.stdin.write(json.dumps(msg) + "\n")
        proc.stdin.flush()
        if notification:
            return None
        while True:
            line = proc.stdout.readline()
            if not line:
                err = proc.stderr.read()
                raise ClientError(f"server closed stdout; stderr: {err[:2000]}")
            try:
                obj = json.loads(line)
            except json.JSONDecodeError:
                continue
            if obj.get("id") == seq:
                return check_response(obj)

    try:
        send(
            "initialize",
            {
                "protocolVersion": "2025-03-26",
                "capabilities": {},
                "clientInfo": CLIENT_INFO,
            },
        )
        send("notifications/initialized", {}, notification=True)
        results = []
        for method, params in calls:
            results.append((method, send(method, params)))
        return results
    finally:
        try:
            proc.stdin.close()
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()


def main(argv=None):
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("list-tools")
    call = sub.add_parser("call-tool")
    call.add_argument("--name", required=True)
    call.add_argument("--arguments", default="{}")
    args = parser.parse_args(argv)
    try:
        if args.cmd == "list-tools":
            calls = [("tools/list", {})]
        else:
            calls = [("tools/call", {"name": args.name, "arguments": json.loads(args.arguments)})]
        for method, result in run(calls):
            print(json.dumps({method: result}, ensure_ascii=False))
    except (ClientError, OSError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
