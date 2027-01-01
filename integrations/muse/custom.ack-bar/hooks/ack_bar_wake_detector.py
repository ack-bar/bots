#!/usr/bin/env python3
"""Hook detector example: wake only on new saved message IDs.

ackbar.py saves heard-but-unread messages under "unread" in
~/.ackbar/script/state.json (ACKBAR_HOME/state.json). Reading "messages"
instead never wakes. "messages" is still tolerated for other saved formats.
Each unread item carries "id" (and a local sequence number "n").
"""
import argparse, json
from pathlib import Path

def message_ids(state):
    if isinstance(state, dict):
        items = list(state.get("unread") or []) + list(state.get("messages") or [])
    else:
        items = state or []
    ids, seen = [], set()
    for item in items:
        value = item.get("id", item.get("n")) if isinstance(item, dict) else item
        if value is None:
            continue
        value = str(value)
        if value not in seen:
            seen.add(value); ids.append(value)
    return ids

def decide(saved_path, hook_state_path):
    saved = json.loads(Path(saved_path).expanduser().read_text()) if Path(saved_path).expanduser().exists() else {}
    seen_path = Path(hook_state_path).expanduser()
    seen = set(json.loads(seen_path.read_text())) if seen_path.exists() else set()
    ids = message_ids(saved)
    new = [i for i in ids if i not in seen]
    seen_path.parent.mkdir(parents=True, exist_ok=True)
    seen_path.write_text(json.dumps(sorted(seen | set(ids))))
    return "WAKE" if new else "SILENT"

def main():
    p = argparse.ArgumentParser()
    p.add_argument("--saved-state", default="~/.ackbar/script/state.json")
    p.add_argument("--hook-state", required=True)
    a = p.parse_args()
    print(decide(a.saved_state, a.hook_state))
    return 0

if __name__ == "__main__":
    raise SystemExit(main())
