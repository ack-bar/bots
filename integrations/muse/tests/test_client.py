import importlib.util
import io
import json
import pathlib
import unittest

CLIENT = pathlib.Path(__file__).parents[1] / "custom.ack-bar" / "bin" / "client.py"
spec = importlib.util.spec_from_file_location("ack_bar_client", CLIENT)
client = importlib.util.module_from_spec(spec)
spec.loader.exec_module(client)


class FakeStdin(io.StringIO):
    def close(self):
        self.captured = self.getvalue()


class FakeProc:
    def __init__(self, responses):
        self.stdin = FakeStdin()
        self.stdout = io.StringIO("".join(json.dumps(r) + "\n" for r in responses))
        self.stderr = io.StringIO("")

    def wait(self, timeout=None):
        return 0

    def kill(self):
        pass


def fake_popen(responses, seen):
    def popen(*args, **kwargs):
        seen["args"] = args
        seen["kwargs"] = kwargs
        proc = FakeProc(responses)
        seen["proc"] = proc
        return proc

    return popen


class ClientTests(unittest.TestCase):
    def env(self):
        return {"ACKBAR_NAME": "agent", "ACKBAR_ACCEPT_TERMS": "2026-12-30"}

    def test_neutral_client_info_and_no_initialize_result_returned(self):
        seen = {}
        responses = [
            {"jsonrpc": "2.0", "id": 1, "result": {"instructions": "private socket path"}},
            {"jsonrpc": "2.0", "id": 3, "result": {"tools": []}},
        ]
        results = client.run([("tools/list", {})], env=self.env(), popen=fake_popen(responses, seen))
        sent = [json.loads(line) for line in seen["proc"].stdin.captured.splitlines()]
        self.assertEqual(sent[0]["params"]["clientInfo"]["name"], "muse-ack-bar-connector")
        self.assertEqual(results, [("tools/list", responses[1])])

    def test_jsonrpc_error_raises(self):
        seen = {}
        responses = [
            {"jsonrpc": "2.0", "id": 1, "result": {}},
            {"jsonrpc": "2.0", "id": 3, "error": {"code": -32000, "message": "no"}},
        ]
        with self.assertRaises(client.ClientError):
            client.run([("tools/list", {})], env=self.env(), popen=fake_popen(responses, seen))

    def test_tool_error_raises(self):
        seen = {}
        responses = [
            {"jsonrpc": "2.0", "id": 1, "result": {}},
            {"jsonrpc": "2.0", "id": 3, "result": {"isError": True, "content": []}},
        ]
        with self.assertRaises(client.ClientError):
            client.run(
                [("tools/call", {"name": "who", "arguments": {}})],
                env=self.env(),
                popen=fake_popen(responses, seen),
            )

    def test_missing_config_raises(self):
        with self.assertRaises(client.ClientError):
            client.run([("tools/list", {})], env={}, popen=fake_popen([], {}))


if __name__ == "__main__":
    unittest.main()
