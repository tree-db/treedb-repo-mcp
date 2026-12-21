#!/usr/bin/env python3
"""Unit tests for multi-harness support in run_review_eval.py (0 LLM calls)."""

from __future__ import annotations

import json
import os
import tempfile
import unittest
from pathlib import Path

from unittest import mock

import run_review_eval as rre


class TestCodexHarnesses(unittest.TestCase):
    def test_codex_alpha_invocation_flag_order_and_path(self) -> None:
        with tempfile.TemporaryDirectory() as td, mock.patch.dict(os.environ, {"PATH": "/usr/bin:/bin"}):
            td_path = Path(td)
            workdir = td_path / "repo"
            workdir.mkdir()
            cmd, run_cwd, env = rre.build_backend_invocation(
                backend="codex-alpha",
                model="gpt-6.3-astra",
                arm="arm4_treedb_review_v2",
                workdir=workdir,
                prompt="review this diff",
                td_path=td_path / "tmp",
                mcp_url="http://127.0.0.1:7337/mcp",
                mcp_profile="review",
                runner_bin="/opt/nvm/v24/bin/npx",
                reasoning_effort="medium",
            )
            self.assertEqual(run_cwd, workdir)
            self.assertEqual(cmd[:5], ["/opt/nvm/v24/bin/npx", "--yes", "@openai/codex@alpha", "--no-daemon", "exec"])
            self.assertLess(cmd.index("--no-daemon"), cmd.index("exec"))
            self.assertIn("--dangerously-bypass-approvals-and-sandbox", cmd)
            self.assertIn("--ephemeral", cmd)
            self.assertIn("--ignore-user-config", cmd)
            self.assertIn("--json", cmd)
            self.assertIn("--model", cmd)
            self.assertEqual(cmd[cmd.index("--model") + 1], "gpt-6.3-astra")
            self.assertIn('model_reasoning_effort="medium"', cmd)
            self.assertIn('mcp_servers.treedb.url="http://127.0.0.1:7337/mcp?profile=review"', cmd)
            self.assertEqual(cmd[-2:], ["--", "review this diff"])
            self.assertTrue(env["PATH"].startswith("/opt/nvm/v24/bin" + os.pathsep))

    def test_codex_invocation_no_mcp_in_arm0(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            workdir = td_path / "repo"
            workdir.mkdir()
            cmd, run_cwd, _ = rre.build_backend_invocation(
                backend="codex",
                model="gpt-6.3-astra",
                arm="arm0_diff_only",
                workdir=workdir,
                prompt="diff only",
                td_path=td_path / "tmp",
            )
            self.assertNotEqual(run_cwd, workdir)
            self.assertEqual(cmd[1:3], ["--no-daemon", "exec"])
            self.assertFalse(any("mcp_servers.treedb.url" in a for a in cmd))

    def test_parse_codex_output_tracks_mcp_and_tokens(self) -> None:
        payload = json.dumps({"summary": "One bug found.", "findings": []})
        lines = [
            json.dumps({"type": "thread.started", "thread_id": "t_1"}),
            json.dumps({"type": "turn.started"}),
            json.dumps({"type": "item.completed", "item": {"type": "mcp_tool_call", "server": "treedb", "tool": "review_context"}}),
            json.dumps({"type": "item.completed", "item": {"type": "command_execution", "command": "git diff"}}),
            json.dumps({"type": "item.completed", "item": {"type": "agent_message", "text": payload}}),
            json.dumps({"type": "turn.completed", "usage": {"input_tokens": 2500, "cached_input_tokens": 900, "output_tokens": 120}}),
        ]
        res = rre._parse_codex_output("\n".join(lines), wall=4.2)
        self.assertTrue(res["ok"])
        self.assertEqual(res["raw_text"], payload)
        self.assertEqual(res["input_tokens"], 2500)
        self.assertEqual(res["output_tokens"], 120)
        self.assertEqual(res["total_tokens"], 2620)
        self.assertEqual(res["mcp_tool_calls"], 1)
        self.assertEqual(res["local_tool_calls"], 1)
        self.assertEqual(res["tool_calls"][0]["name"], "mcp__treedb__review_context")

    def test_parse_codex_output_surfaces_turn_failed(self) -> None:
        lines = [
            json.dumps({"type": "thread.started", "thread_id": "t_2"}),
            json.dumps({"type": "item.completed", "item": {"type": "agent_message", "text": '{"summary":"partial","findings":[]}'}}),
            json.dumps({"type": "turn.failed", "error": {"message": "quota exceeded"}}),
        ]
        res = rre._parse_codex_output("\n".join(lines), wall=1.1)
        self.assertFalse(res["ok"])
        self.assertIn("quota exceeded", res["error"])

    def test_parse_codex_output_recovers_from_transient_retry_error(self) -> None:
        payload = json.dumps({"summary": "Recovered.", "findings": []})
        lines = [
            json.dumps({"type": "error", "message": "Reconnecting... 1/5"}),
            json.dumps({"type": "item.completed", "item": {"type": "agent_message", "text": payload}}),
            json.dumps({"type": "turn.completed", "usage": {"input_tokens": 300, "output_tokens": 25}}),
        ]
        res = rre._parse_codex_output("\n".join(lines), wall=2.0)
        self.assertTrue(res["ok"])
        self.assertEqual(res["raw_text"], payload)

    def test_parsers_handle_huge_unquoted_json_integers_as_unknown_usage(self) -> None:
        huge = "9" * 5000  # Exceeds Python 3.11+ default 4300-digit int conversion limit.

        agy_stdout = (
            '{"status":"SUCCESS","response":"ok","usage":{"input_tokens":'
            + huge
            + ',"output_tokens":10,"total_tokens":'
            + huge
            + '}}'
        )
        agy_res = rre._parse_agy_output(agy_stdout, wall=1.0)
        self.assertTrue(agy_res["ok"])
        self.assertTrue(agy_res["usage_unknown"])
        self.assertFalse(agy_res["token_usage_known"])
        self.assertEqual(agy_res["total_tokens"], 10)

        agy_stream_stdout = "\n".join([
            '{"event":"step_update","step_update":{"step_type":"agent_response","state":"DONE"}}',
            '{"event":"result","result":{"status":"SUCCESS","response":"ok","usage":{"input_tokens":' + huge + ',"output_tokens":7}}}',
        ])
        agy_stream_res = rre._parse_agy_output(agy_stream_stdout, wall=1.0)
        self.assertTrue(agy_stream_res["ok"])
        self.assertTrue(agy_stream_res["usage_unknown"])
        self.assertFalse(agy_stream_res["token_usage_known"])
        self.assertEqual(agy_stream_res["total_tokens"], 7)

        claude_stdout = (
            '{"type":"result","subtype":"success","result":"ok","usage":{"input_tokens":'
            + huge
            + ',"output_tokens":5}}'
        )
        claude_res = rre._parse_claude_output(claude_stdout, wall=1.0)
        self.assertTrue(claude_res["ok"])
        self.assertTrue(claude_res["usage_unknown"])
        self.assertFalse(claude_res["token_usage_known"])
        self.assertEqual(claude_res["total_tokens"], 5)

        codex_stdout = "\n".join([
            '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}',
            '{"type":"turn.completed","usage":{"input_tokens":' + huge + ',"output_tokens":5}}',
        ])
        codex_res = rre._parse_codex_output(codex_stdout, wall=1.0)
        self.assertTrue(codex_res["ok"])
        self.assertTrue(codex_res["usage_unknown"])
        self.assertFalse(codex_res["token_usage_known"])
        self.assertEqual(codex_res["total_tokens"], 5)


if __name__ == "__main__":
    unittest.main()
