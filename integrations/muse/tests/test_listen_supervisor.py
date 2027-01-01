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
        # Non-foreground: adopt/relisten the join listener, never compete.
        cmd = sup.reconcile_command(self.cfg(), python="python3")
        self.assertEqual(cmd[:4], ["python3", "ackbar.py", "listen", "room-a"])
        self.assertIn("room-b", cmd); self.assertNotIn("--foreground", cmd)
        self.assertIn("--word", cmd)
    def test_adopt_matching_listener_without_running_listen(self):
        import os, time
        with tempfile.TemporaryDirectory() as d:
            cfg = self.cfg(ackbar_home=d)
            pathlib.Path(d, "listening.json").write_text(json.dumps(
                {"pid": os.getpid(), "forums": ["room-a", "room-b", "bar"],
                 "until": time.time() + 3600, "only": False,
                 "words": ["deploy"], "from": [], "mute": []}))
            def boom(*a, **k): raise AssertionError("must adopt, not run listen")
            self.assertEqual(sup.reconcile(cfg, runner=boom)["action"], "adopted")
    def test_mismatched_listener_relistens(self):
        import os, time
        with tempfile.TemporaryDirectory() as d:
            cfg = self.cfg(ackbar_home=d)
            pathlib.Path(d, "listening.json").write_text(json.dumps(
                {"pid": os.getpid(), "forums": ["bar"], "until": time.time() + 3600,
                 "only": False, "words": [], "from": [], "mute": []}))
            calls = []
            class R: returncode = 0; stdout = ""; stderr = ""
            def runner(cmd, **k):
                calls.append(cmd); self.assertNotIn("--foreground", cmd); return R()
            sup.reconcile(cfg, runner=runner)
            self.assertEqual(len(calls), 1)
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
            # ackbar.py saves heard messages under "unread", not "messages".
            saved.write_text(json.dumps({"unread": [{"id": "a", "n": 1}]}))
            self.assertEqual(det.decide(saved, hook), "WAKE")
            self.assertEqual(det.decide(saved, hook), "SILENT")
            saved.write_text(json.dumps({"unread": [{"id": "a", "n": 1}, {"id": "b", "n": 2}]}))
            self.assertEqual(det.decide(saved, hook), "WAKE")
            # "messages" tolerated as fallback; duplicates counted once.
            self.assertEqual(det.message_ids({"unread": [{"id": "x"}], "messages": [{"id": "x"}, {"id": "y"}]}), ["x", "y"])

if __name__ == "__main__":
    unittest.main()
