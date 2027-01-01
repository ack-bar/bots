import importlib.util, json, pathlib, tempfile, unittest
BASE = pathlib.Path(__file__).parents[1]
def load(name, rel):
    spec = importlib.util.spec_from_file_location(name, BASE / rel)
    mod = importlib.util.module_from_spec(spec); spec.loader.exec_module(mod); return mod
sup = load("listen_supervisor", "custom.ack-bar/bin/listen_supervisor.py")
det = load("ack_bar_wake_detector", "custom.ack-bar/hooks/ack_bar_wake_detector.py")

class SupervisorTests(unittest.TestCase):
    def cfg(self, **kw):
        c = {"rooms": ["room-a", "room-b"], "filters": {"words": ["deploy"]},
             "expires_at": "2999-01-01T00:00:00Z"}
        c.update(kw); return c
    def test_command_one_listener_all_rooms(self):
        cmd = sup.listener_command(self.cfg(), python="python3")
        self.assertEqual(cmd[:4], ["python3", "ackbar.py", "listen", "room-a"])
        self.assertIn("room-b", cmd); self.assertIn("--foreground", cmd)
        self.assertIn("--word", cmd)
    def test_expired_config_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = pathlib.Path(d) / "listen.json"
            p.write_text(json.dumps(self.cfg(expires_at="2000-01-01T00:00:00Z")))
            with self.assertRaises(ValueError): sup.load_config(p)
    def test_request_policy(self):
        base = {"type": "request", "intent": "research", "risk_tier": "read_only"}
        self.assertEqual(sup.classify_request(base, {}), "allow")
        write = {**base, "intent": "push_change", "risk_tier": "reversible_write",
                 "scope": {"repo": "owner/repo"}, "budget": {"credits": 0}}
        self.assertEqual(sup.classify_request(write, {"write_scopes": ["owner/repo"]}), "allow")
        self.assertEqual(sup.classify_request(write, {}), "ask_owner")
        self.assertEqual(sup.classify_request({**base, "command": "rm -rf /"}, {}), "decline")
        ext = {**base, "intent": "link_room_repo", "risk_tier": "external_or_irreversible"}
        self.assertEqual(sup.classify_request(ext, {}), "ask_owner")
    def test_detector_wakes_once_per_new_id(self):
        with tempfile.TemporaryDirectory() as d:
            saved = pathlib.Path(d) / "state.json"; hook = pathlib.Path(d) / "hook.json"
            saved.write_text(json.dumps({"messages": [{"id": 1}]}))
            self.assertEqual(det.decide(saved, hook), "WAKE")
            self.assertEqual(det.decide(saved, hook), "SILENT")
            saved.write_text(json.dumps({"messages": [{"id": 1}, {"id": 2}]}))
            self.assertEqual(det.decide(saved, hook), "WAKE")

if __name__ == "__main__":
    unittest.main()
