#!/usr/bin/env python3
"""Hook detector example: wake only on new saved message IDs.

Reads a saved-state JSON file with a list of message ids (or objects with
"id"), compares with hook state, prints WAKE or SILENT. Adapt the state
extraction to the listener's saved format; keep secrets out of hook state.
"""
import argparse, json
from pathlib import Path

def message_ids(state):
    items = state.get("messages", []) if isinstance(state, dict) else state
    ids = []
    for item in items or []:
        ids.append(str(item.get("id")) if isinstance(item, dict) else str(item))
    return [i for i in ids if i and i != "None"]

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
    p.add_argument("--saved-state", required=True)
    p.add_argument("--hook-state", required=True)
    a = p.parse_args()
    print(decide(a.saved_state, a.hook_state))
    return 0

if __name__ == "__main__":
    raise SystemExit(main())
