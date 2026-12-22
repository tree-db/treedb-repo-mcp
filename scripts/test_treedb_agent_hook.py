"""End-to-end tests for treedb-agent-hook.sh against a local HTTP server."""

import http.server
import json
import os
import pathlib
import re
import subprocess
import tempfile
import threading
import unittest

HOOK = pathlib.Path(__file__).with_name("treedb-agent-hook.sh")


def usage_line(message_id, uncached, cached, output):
    return {
        "type": "assistant",
        "message": {
            "id": message_id,
            "usage": {
                "input_tokens": uncached,
                "cache_read_input_tokens": cached,
                "cache_creation_input_tokens": 0,
                "output_tokens": output,
            },
        },
    }


class HookTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = pathlib.Path(self.tmp.name)
        self.posts = posts = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                body = self.rfile.read(int(self.headers["Content-Length"]))
                posts.append(json.loads(body))
                self.send_response(200)
                self.end_headers()

            def log_message(self, *args):
                pass

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def run_hook(self, event, client="claude-code", throttle="0", **payload):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("TREEDB_", "CLAUDE"))}
        env.update(
            HOME=str(self.dir),
            TREEDB_MCP_URL=f"http://127.0.0.1:{self.server.server_port}/mcp",
            TREEDB_HOOK_STATE_DIR=str(self.dir / "state"),
            TREEDB_HOOK_CLIENT=client,
            TREEDB_HOOK_EVENT=event,
            TREEDB_HOOK_THROTTLE_SEC=throttle,
            TREEDB_HOOK_SYNC="1",
        )
        payload.setdefault("session_id", "abcd1234-0000")
        payload.setdefault("cwd", str(self.dir))
        result = subprocess.run(
            ["sh", str(HOOK)], input=json.dumps(payload), env=env,
            capture_output=True, text=True, timeout=20,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.strip()

    def append(self, name, *objects):
        path = self.dir / name
        with path.open("a", encoding="utf-8") as handle:
            for obj in objects:
                handle.write(json.dumps(obj) + "\n")
        return str(path)

    def test_claude_response_is_counted_once_across_lines_and_runs(self):
        path = self.append(
            "claude.jsonl",
            usage_line("msg_1", 10, 100, 1),
            usage_line("msg_1", 10, 100, 5),
        )
        self.run_hook("PostToolUse", transcript_path=path)
        self.append("claude.jsonl", usage_line("msg_1", 10, 100, 7), usage_line("msg_2", 20, 0, 3))
        self.run_hook("PostToolUse", transcript_path=path)
        last = self.posts[-1]
        self.assertEqual(last["token_input_total"], 130)
        self.assertEqual(last["token_cache_read"], 100)
        self.assertEqual(last["token_output_total"], 10)
        self.assertEqual(last["llm_calls"], 2)
        self.assertEqual(last["llm_cache_hits"], 1)

    def test_claude_stop_status_follows_pending_work(self):
        shell = {"id": "b1", "type": "shell", "status": "running"}
        ours = {"id": "m1", "type": "monitor", "command": "sh /p/treedb-peer-messages.sh"}
        ci = {"id": "m2", "type": "monitor", "command": "gh run watch 1"}
        cases = [
            ([shell], [], "working"),
            ([ours, shell], [], "working"),
            ([ci], [], "working"),
            ([], [{"id": "c1", "schedule": "0 9 * * *"}], "working"),
            ([ours], [], "idle"),
            ([], [], "idle"),
        ]
        for tasks, crons, want in cases:
            with self.subTest(tasks=tasks, crons=crons):
                self.run_hook("Stop", background_tasks=tasks, session_crons=crons)
                self.assertEqual(self.posts[-1]["status"], want)

    def test_stop_output_per_client(self):
        self.assertEqual(self.run_hook("Stop"), "{}")
        self.assertEqual(self.run_hook("Stop", client="antigravity"), '{"decision":""}')

    def test_subagent_events_keep_session_status(self):
        self.run_hook("UserPromptSubmit")
        self.run_hook("Stop", agent_id="agent-1", agent_type="Explore")
        self.run_hook("Stop")
        self.run_hook("SubagentStop", agent_id="agent-1", agent_type="Explore")
        self.assertEqual([p["status"] for p in self.posts], ["working", "working", "idle", "idle"])

    def test_claude_is_detected_without_client_hint(self):
        env = {**os.environ, "CLAUDE_CODE_SESSION_ID": "s", "TREEDB_HOOK_EVENT": "Stop",
               "TREEDB_MCP_URL": "http://127.0.0.1:9", "TREEDB_HOOK_STATE_DIR": str(self.dir)}
        env.pop("TREEDB_HOOK_CLIENT", None)
        out = subprocess.run(["sh", str(HOOK)], input="{}", env=env, capture_output=True, text=True, timeout=20)
        self.assertEqual(out.stdout.strip(), "{}")

    def test_session_end_is_not_throttled(self):
        self.run_hook("Stop", throttle="600")
        self.run_hook("SessionEnd", throttle="600")
        self.assertEqual([p["status"] for p in self.posts], ["idle", "offline"])

    def test_default_url_is_loopback(self):
        text = HOOK.read_text(encoding="utf-8")
        self.assertIn("${TREEDB_MCP_URL:-http://127.0.0.1:7337}", text)
        self.assertIsNone(re.search(r"\b192\.168\.", text))

    def test_codex_cumulative_usage_is_unchanged(self):
        def count(total):
            return {"type": "event_msg", "payload": {"type": "token_count", "info": {
                "total_token_usage": {"input_tokens": total, "cached_input_tokens": 0, "output_tokens": 1}}}}

        path = self.append("codex.jsonl", count(50), count(80))
        self.run_hook("PostToolUse", client="codex", transcript_path=path)
        self.assertEqual(self.posts[-1]["token_input_total"], 80)
        self.assertEqual(self.posts[-1]["llm_calls"], 2)

    def test_codex_bridge_supplies_the_reply_for_codex_only(self):
        bridge = self.dir / ".codex" / "treedb-bridge" / "hook.py"
        bridge.parent.mkdir(parents=True)
        bridge.write_text(
            "import json, sys\n"
            "print(json.dumps([sys.argv[1], json.load(open(sys.argv[2]))['prompt']]))\n"
        )
        self.assertEqual(self.run_hook("UserPromptSubmit", client="codex", prompt="hi"), '["UserPromptSubmit", "hi"]')
        self.assertEqual(self.posts[-1]["status"], "working")
        self.assertNotIn("hi", self.posts[-1].values())
        self.assertEqual(self.run_hook("UserPromptSubmit", prompt="hi"), "{}")

        for body in ("print('partial'); raise SystemExit(1)", ""):
            with self.subTest(bridge=body):
                bridge.write_text(body)
                self.assertEqual(self.run_hook("PostToolUse", client="codex"), "{}")
                self.assertEqual(self.run_hook("Stop", client="codex"), '{"decision":""}')

    def test_antigravity_fully_idle_is_unchanged(self):
        self.run_hook("Stop", client="antigravity", fullyIdle=False)
        self.run_hook("Stop", client="antigravity", fullyIdle=True)
        self.assertEqual([p["status"] for p in self.posts], ["working", "idle"])


if __name__ == "__main__":
    unittest.main()
