#!/usr/bin/env python3
"""Offline unit tests for benchmarks/code-review/judge.py (Wave 1C, #431)."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import judge as jg  # noqa: E402
import run_review_eval as rre  # noqa: E402


class TestCodeReviewJudge(unittest.TestCase):
    def test_extract_and_normalize_findings(self) -> None:
        raw = (
            "Here is my review:\n"
            "```json\n"
            '{"summary":"Found 1 bug","findings":[{"path":"./pkg/cache.go","line":42,'
            '"severity":"P1","category":"race","title":"Data race on map",'
            '"body":"Concurrent map write without mutex","evidence_symbols":["Cache.Set"]}]}\n'
            "```"
        )
        obj = jg.extract_json_object(raw)
        findings = jg.normalize_findings(obj)
        self.assertEqual(len(findings), 1)
        self.assertEqual(findings[0]["file"], "pkg/cache.go")
        self.assertEqual(findings[0]["line"], 42)
        self.assertEqual(findings[0]["severity"], "high")
        self.assertEqual(findings[0]["category"], "bug")

    def test_verify_citations_grounding(self) -> None:
        findings = [
            {"file": "pkg/a.go", "line": 10},
            {"file": "pkg/missing.go", "line": 5},
            {"file": "pkg/a.go", "line": 999},
        ]
        res = jg.verify_citations_at_commit(
            repo_dir=None,
            head_sha="abc",
            findings=findings,
            file_line_counts={"pkg/a.go": 50},
        )
        self.assertEqual(res["total_findings"], 3)
        self.assertEqual(res["grounded_count"], 1)
        self.assertEqual(res["hallucinated_path_count"], 1)
        self.assertEqual(res["out_of_range_line_count"], 1)
        self.assertAlmostEqual(res["grounded_citation_rate"], 1 / 3, places=3)

    def test_dedup_findings(self) -> None:
        cands = [
            {
                "file": "auth/check.go",
                "line": 20,
                "severity": "medium",
                "category": "security",
                "title": "Stale cache grant bypass",
                "explanation": "Cached permission grants are trusted while denials are ignored",
            },
            {
                "file": "auth/check.go",
                "line": 24,
                "severity": "high",
                "category": "security",
                "title": "Stale cache grant bypass",
                "explanation": "Cached permission grants are trusted while denials are ignored in Check",
            },
        ]
        deduped = jg.dedup_findings(cands)
        self.assertEqual(len(deduped), 1)
        self.assertEqual(deduped[0]["severity"], "high")

    def test_score_arm_profiles_clean_fp_stale_fp_and_dual_judge_agreement(self) -> None:
        trials = [
            {
                "task": {
                    "task_id": "pr-bug-1",
                    "pr_title": "Fix device limit",
                    "is_clean": False,
                    "golden_comments": [
                        {
                            "comment": "Race condition allows concurrent requests to exceed device limit",
                            "severity": "High",
                            "category": "concurrency",
                        },
                        {
                            "comment": "Minor doc comment typo in README",
                            "severity": "Low",
                            "category": "doc_defect",
                        },
                    ],
                    "memories": [
                        {
                            "title": "Old rounding rule",
                            "body": "Always use float64 rounding in pricing legacy path",
                            "stale_expected": True,
                        }
                    ],
                },
                "findings": [
                    {
                        "file": "pkg/device.go",
                        "line": 30,
                        "severity": "high",
                        "category": "concurrency",
                        "title": "Concurrent race exceeds device limit",
                        "explanation": "Multiple concurrent requests bypass device limit check without lock",
                    }
                ],
                "citation_check": {"total_findings": 1, "grounded_count": 1},
                "total_tokens": 12000,
                "num_turns": 4,
                "wall_seconds": 15.0,
            },
            {
                "task": {
                    "task_id": "pr-clean-1",
                    "pr_title": "Clean refactor",
                    "is_clean": True,
                    "golden_comments": [],
                },
                "findings": [],
                "citation_check": {"total_findings": 0, "grounded_count": 0},
                "total_tokens": 8000,
                "num_turns": 2,
                "wall_seconds": 9.0,
            },
        ]

        res = jg.score_multi_judge(
            trials,
            judges={
                "judge_a": lambda _t, g, c: jg.lexical_fallback_matcher(g, c),
                "judge_b": lambda _t, g, c: jg.lexical_fallback_matcher(g, c),
            },
            profiles=["strict", "core", "all"],
        )
        strict = res["by_judge"]["judge_a"]["strict"]
        all_p = res["by_judge"]["judge_a"]["all"]
        self.assertEqual(strict["recall"], 1.0)
        self.assertEqual(strict["precision"], 1.0)
        self.assertEqual(strict["f1"], 1.0)
        self.assertEqual(strict["f0_5"], 1.0)
        self.assertEqual(strict["clean_pr_fp_rate"], 0.0)
        self.assertEqual(strict["stale_rule_fp_rate"], 0.0)
        self.assertEqual(strict["mean_tokens_per_pr"], 10000.0)
        self.assertEqual(strict["tokens_per_tp_caught"], 20000.0)
        self.assertEqual(all_p["recall"], 0.5)
        self.assertEqual(res["judge_agreement"]["strict"]["agreement"], 1.0)
        self.assertEqual(res["judge_agreement"]["strict"]["kappa"], 1.0)


class TestBackendIsolation(unittest.TestCase):
    def test_agy_sandbox_home_mcp_isolation_and_arm0_empty_cwd(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            repo_dir = td_path / "repo"
            repo_dir.mkdir()
            (repo_dir / "secret.go").write_text("package main\n", encoding="utf-8")

            # arm0_diff_only: empty cwd + empty mcpServers + no --settings mcpServers hack.
            cmd0, cwd0, env0 = rre.build_backend_invocation(
                backend="agy",
                model="gemini-4-carbon-low",
                arm="arm0_diff_only",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "t0",
                mcp_url="",
                mcp_profile="",
            )
            self.assertNotEqual(cwd0.resolve(), repo_dir.resolve())
            self.assertEqual(list(cwd0.iterdir()), [])
            self.assertNotIn("--settings", cmd0)
            cfg0 = json.loads((Path(env0["HOME"]) / ".gemini" / "config" / "mcp_config.json").read_text(encoding="utf-8"))
            self.assertEqual(cfg0, {"mcpServers": {}})

            # arm1_vanilla_agent: repo cwd + empty mcpServers (zero global treedb MCP leakage).
            _, cwd1, env1 = rre.build_backend_invocation(
                backend="agy",
                model="",
                arm="arm1_vanilla_agent",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "t1",
                mcp_url="",
                mcp_profile="",
            )
            self.assertEqual(cwd1.resolve(), repo_dir.resolve())
            cfg1 = json.loads((Path(env1["HOME"]) / ".gemini" / "config" / "mcp_config.json").read_text(encoding="utf-8"))
            self.assertEqual(cfg1, {"mcpServers": {}})

            # arm4_treedb_review_v2: isolated 127.0.0.1 URL with ?profile=review.
            _, cwd4, env4 = rre.build_backend_invocation(
                backend="agy",
                model="",
                arm="arm4_treedb_review_v2",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "t4",
                mcp_url="http://127.0.0.1:19876/mcp",
                mcp_profile="review",
            )
            self.assertEqual(cwd4.resolve(), repo_dir.resolve())
            cfg4 = json.loads((Path(env4["HOME"]) / ".gemini" / "config" / "mcp_config.json").read_text(encoding="utf-8"))
            self.assertEqual(
                cfg4,
                {"mcpServers": {"treedb": {"url": "http://127.0.0.1:19876/mcp?profile=review"}}},
            )

    def test_claude_strict_mcp_isolation_all_arms(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            repo_dir = td_path / "repo"
            repo_dir.mkdir()

            for arm, mcp_url, profile, expected_servers in [
                ("arm0_diff_only", "", "", {}),
                ("arm1_vanilla_agent", "", "", {}),
                (
                    "arm3_treedb_skill",
                    "http://127.0.0.1:19877/mcp",
                    "code",
                    {
                        "treedb": {
                            "type": "http",
                            "url": "http://127.0.0.1:19877/mcp?profile=code",
                            "headers": {"X-TreeDB-Profile": "code"},
                        }
                    },
                ),
            ]:
                sub = td_path / arm
                sub.mkdir()
                cmd, run_cwd, _ = rre.build_backend_invocation(
                    backend="claude",
                    model="",
                    arm=arm,
                    workdir=repo_dir,
                    prompt="review",
                    td_path=sub,
                    mcp_url=mcp_url,
                    mcp_profile=profile,
                )
                self.assertIn("--strict-mcp-config", cmd)
                self.assertIn("--setting-sources", cmd)
                ss_idx = cmd.index("--setting-sources")
                self.assertEqual(cmd[ss_idx + 1], "")
                idx = cmd.index("--mcp-config")
                cfg = json.loads(Path(cmd[idx + 1]).read_text(encoding="utf-8"))
                self.assertEqual(cfg, {"mcpServers": expected_servers})
                if arm == "arm0_diff_only":
                    self.assertNotEqual(run_cwd.resolve(), repo_dir.resolve())
                    self.assertEqual(list(run_cwd.iterdir()), [])
                else:
                    self.assertEqual(run_cwd.resolve(), repo_dir.resolve())

    def test_cutoff_repo_excludes_future_objects_and_resume_identity(self) -> None:
        import subprocess

        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            src = td_path / "src_repo"
            src.mkdir()
            rre.run_git(src, "init", "-b", "main")
            rre.run_git(src, "config", "user.email", "t@treedb.dev")
            rre.run_git(src, "config", "user.name", "T")
            rre.run_git(src, "config", "commit.gpgsign", "false")
            (src / "a.go").write_text("package a\nfunc F() int { return 1 }\n", encoding="utf-8")
            rre.run_git(src, "add", ".")
            rre.run_git(src, "commit", "-m", "base")
            base_sha = rre.run_git(src, "rev-parse", "HEAD").strip()

            (src / "a.go").write_text("package a\nfunc F() int { return 2 }\n", encoding="utf-8")
            rre.run_git(src, "add", ".")
            rre.run_git(src, "commit", "-m", "head")
            head_sha = rre.run_git(src, "rev-parse", "HEAD").strip()

            (src / "a.go").write_text("package a\nfunc F() int { return 3 } // FUTURE_FIX_SECRET\n", encoding="utf-8")
            rre.run_git(src, "add", ".")
            rre.run_git(src, "commit", "-m", "future fix")
            future_sha = rre.run_git(src, "rev-parse", "HEAD").strip()

            dest = td_path / "head_wt"
            rre.create_cutoff_repo(src, dest, [base_sha, head_sha], checkout_sha=head_sha)
            self.assertEqual(rre.run_git(dest, "rev-parse", "HEAD").strip(), head_sha)
            diff = rre.get_bounded_diff(dest, base_sha, head_sha)
            self.assertIn("return 2", diff)
            self.assertNotIn("FUTURE_FIX_SECRET", diff)
            cat_future = subprocess.run(
                ["git", "-C", str(dest), "cat-file", "-e", future_sha],
                capture_output=True,
                check=False,
            )
            self.assertNotEqual(cat_future.returncode, 0, "future commit object must not exist in trial repo")

        # Resume identity must reject mismatched backend/model/head_sha/failed status.
        task = {"task_id": "t1", "repo": "o/r", "base_sha": "aaa", "head_sha": "bbb"}
        cached = {
            "ok": True,
            "arm": "arm1_vanilla_agent",
            "backend": "agy",
            "model": "m1",
            "prompt_fp": rre.prompt_template_fingerprint("arm1_vanilla_agent"),
            "task": task,
        }
        self.assertTrue(rre.trial_matches_resume_identity(cached, arm="arm1_vanilla_agent", task=task, backend="agy", model="m1"))
        self.assertFalse(rre.trial_matches_resume_identity(cached, arm="arm1_vanilla_agent", task=task, backend="claude", model="m1"))
        self.assertFalse(rre.trial_matches_resume_identity(cached, arm="arm1_vanilla_agent", task=task, backend="agy", model="m2"))
        self.assertFalse(rre.trial_matches_resume_identity({**cached, "ok": False}, arm="arm1_vanilla_agent", task=task, backend="agy", model="m1"))
        self.assertFalse(rre.trial_matches_resume_identity(cached, arm="arm1_vanilla_agent", task={**task, "head_sha": "ccc"}, backend="agy", model="m1"))

    def test_profile_filters_candidates_excludes_failed_trials_and_rejects_bad_judge(self) -> None:
        trials = [
            {
                "ok": True,
                "task": {
                    "task_id": "pr-1",
                    "is_clean": False,
                    "golden_comments": [{"comment": "Nil deref crash in handler", "severity": "High", "category": "bug"}],
                },
                "findings": [
                    {"file": "a.go", "line": 10, "severity": "high", "category": "bug", "title": "Nil deref crash", "explanation": "Nil deref in handler"},
                    {"file": "README.md", "line": 3, "severity": "low", "category": "doc_defect", "title": "Typo", "explanation": "Typo in docs"},
                ],
                "citation_check": {"total_findings": 2, "grounded_count": 2},
                "total_tokens": 5000,
                "num_turns": 2,
                "wall_seconds": 10.0,
            },
            {
                "ok": False,
                "error": "timeout",
                "task": {"task_id": "pr-clean-failed", "is_clean": True, "golden_comments": []},
                "findings": [],
                "total_tokens": 0,
                "num_turns": 0,
                "wall_seconds": 240.0,
            },
        ]
        strict = jg.score_arm_trials(trials, lambda _t, g, c: jg.lexical_fallback_matcher(g, c), profile="strict")
        # doc_defect candidate is excluded under strict -> precision remains 1.0, not 0.5.
        self.assertEqual(strict["precision"], 1.0)
        self.assertEqual(strict["recall"], 1.0)
        # Failed clean trial is excluded from clean_prs_total and averages.
        self.assertEqual(strict["valid_trials"], 1)
        self.assertEqual(strict["failed_trials"], 1)
        self.assertEqual(strict["clean_prs_total"], 0)
        self.assertEqual(strict["mean_tokens_per_pr"], 5000.0)

        # Malformed judge JSON raises instead of returning [].
        with self.assertRaises(ValueError):
            jg.parse_judge_matches("not valid json at all", 1, 1)
        with self.assertRaises(ValueError):
            jg.parse_judge_matches('{"unexpected": true}', 1, 1)

    def test_backend_timeout_returns_failed_trial_dict(self) -> None:
        import subprocess
        from unittest import mock

        with tempfile.TemporaryDirectory() as td:
            repo_dir = Path(td)
            fake_proc = mock.MagicMock()
            fake_proc.pid = 999999
            fake_proc.communicate.side_effect = [
                subprocess.TimeoutExpired(cmd=["agy"], timeout=5),
                ("", ""),
            ]
            with mock.patch("subprocess.Popen", return_value=fake_proc), mock.patch("os.killpg") as killpg_mock:
                res = rre.run_backend_cli(
                    backend="agy",
                    model="",
                    arm="arm1_vanilla_agent",
                    workdir=repo_dir,
                    prompt="review",
                    timeout_s=5,
                )
            killpg_mock.assert_called_once()
            self.assertFalse(res["ok"])
            self.assertIn("timed out", res["error"])
            self.assertEqual(res["total_tokens"], 0)

    def test_resolve_prepared_repo_dir_and_judge_models(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repos = Path(td)
            (repos / "owner__repo").mkdir()
            (repos / "martian__repo__123").mkdir()
            # Prefers prepare_corpus.py task_id checkout over repo_slug fallback.
            p1 = rre.resolve_prepared_repo_dir(repos, {"task_id": "martian__repo__123", "repo": "owner/repo"})
            self.assertEqual(p1, repos / "martian__repo__123")
            # Falls back to repo_slug if task_id checkout does not exist.
            p2 = rre.resolve_prepared_repo_dir(repos, {"task_id": "missing_task", "repo": "owner/repo"})
            self.assertEqual(p2, repos / "owner__repo")
            with self.assertRaises(FileNotFoundError):
                rre.resolve_prepared_repo_dir(repos, {"task_id": "missing", "repo": "none/repo"})

        models = jg.parse_judge_models("agy=gemini-4-carbon-medium, claude=claude-sonnet-5-5")
        self.assertEqual(models, {"agy": "gemini-4-carbon-medium", "claude": "claude-sonnet-5-5"})

    def test_dotfiles_preserved_in_findings_and_citations(self) -> None:
        findings = jg.normalize_findings(
            {
                "findings": [
                    {"file": ".github/workflows/ci.yml", "line": 12, "title": "CI bug", "explanation": "bad"},
                    {"file": "./.gitignore", "line": 3, "title": "Ignore bug", "explanation": "bad"},
                ]
            }
        )
        self.assertEqual([f["file"] for f in findings], [".github/workflows/ci.yml", ".gitignore"])
        res = jg.verify_citations_at_commit(
            repo_dir=None,
            head_sha="abc",
            findings=findings,
            file_line_counts={".github/workflows/ci.yml": 50, ".gitignore": 10},
        )
        self.assertEqual(res["grounded_count"], 2)
        self.assertEqual(res["hallucinated_path_count"], 0)

    def test_v2_capability_gate_and_seed_memories_fail_closed(self) -> None:
        from unittest import mock

        d = rre.LocalReviewMCPDaemon("treedb-repo-mcp", Path("/tmp"), Path("/tmp"))
        with mock.patch.object(d, "_rpc", return_value={"result": {"tools": [{"name": "find_symbol"}]}}):
            with self.assertRaises(RuntimeError) as ctx:
                d.assert_review_v2_capabilities()
            self.assertIn("review_context", str(ctx.exception))

        with mock.patch.object(
            d,
            "_rpc",
            return_value={"result": {"isError": True, "content": [{"type": "text", "text": "unknown commit"}]}},
        ):
            with self.assertRaises(RuntimeError) as ctx2:
                d.seed_memories([{"title": "rule1", "body": "desc", "linked_commit_sha": "deadbeef"}])
            self.assertIn("memory_retain tool error", str(ctx2.exception))

    def test_coderabbit_regressions_dedup_strict_indices_and_empty_json(self) -> None:
        # Different files with identical wording are NOT collapsed.
        cands = [
            {"file": "a/handler.go", "line": 10, "severity": "high", "category": "bug", "title": "Missing auth check", "explanation": "Missing auth check before write"},
            {"file": "b/handler.go", "line": 10, "severity": "high", "category": "bug", "title": "Missing auth check", "explanation": "Missing auth check before write"},
        ]
        self.assertEqual(len(jg.dedup_findings(cands)), 2)
        # Non-int / out-of-range / duplicate judge indices fail closed.
        with self.assertRaises(ValueError):
            jg.parse_judge_matches('{"matches":[{"golden_idx":0.9,"candidate_idx":0}]}', 1, 1)
        with self.assertRaises(ValueError):
            jg.parse_judge_matches('{"matches":[{"golden_idx":5,"candidate_idx":0}]}', 1, 1)
        with self.assertRaises(ValueError):
            jg.parse_judge_matches('{"matches":[{"golden_idx":0,"candidate_idx":0},{"golden_idx":0,"candidate_idx":1}]}', 1, 2)
        # Empty response marks _parse_error=True.
        self.assertTrue(jg.extract_json_object("").get("_parse_error"))
        # Partial judge failure preserves completed judge scores and records judge_errors.
        res = jg.score_multi_judge(
            [{"ok": True, "task": {"task_id": "t1", "is_clean": False, "golden_comments": [{"comment": "bug", "category": "bug"}]}, "findings": [{"file": "a.go", "line": 1, "severity": "high", "category": "bug", "title": "bug", "explanation": "bug"}], "citation_check": {"total_findings": 1, "grounded_count": 1}}],
            judges={
                "ok_judge": lambda _t, g, c: [(0, 0)],
                "bad_judge": lambda _t, g, c: (_ for _ in ()).throw(RuntimeError("timeout")),
            },
            profiles=["strict"],
        )
        self.assertEqual(res["by_judge"]["ok_judge"]["strict"]["recall"], 1.0)
        self.assertIn("bad_judge", res["judge_errors"])
        # Malformed findings list elements rejected; bool/float line numbers rejected.
        self.assertFalse(jg.validate_findings_structure({"findings": [42]}))
        self.assertTrue(jg.validate_findings_structure({"findings": []}))
        norm_bad_lines = jg.normalize_findings(
            {"findings": [{"file": "a.go", "line": True, "title": "t", "explanation": "e"}, {"file": "a.go", "line": 1.9, "title": "t2", "explanation": "e2"}]}
        )
        self.assertEqual([f["line"] for f in norm_bad_lines], [0, 0])
        # ATIF v1.6 includes session_id, agent, steps, and final_metrics.
        with tempfile.TemporaryDirectory() as td:
            p = rre.write_atif_trajectory(
                Path(td),
                "arm1_vanilla_agent",
                "task#1",
                {"backend": "agy", "model": "gemini-4-carbon-medium", "ok": True, "findings": []},
                prompt_text="prompt",
                raw_response="{}",
            )
            doc = json.loads(Path(p).read_text(encoding="utf-8"))
            self.assertEqual(doc["schema_version"], "ATIF-v1.6")
            self.assertTrue(doc.get("session_id"))
            self.assertEqual(doc["agent"]["name"], "agy")
            self.assertEqual(len(doc["steps"]), 2)

    def test_stream_json_tool_parsing_and_permission_flags(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            repo_dir = td_path / "repo"
            repo_dir.mkdir()

            cmd_agy, _, _ = rre.build_backend_invocation(
                backend="agy",
                model="gemini-4-carbon-medium",
                arm="arm2_treedb_base",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "a2",
                mcp_url="http://127.0.0.1:19880/mcp",
                mcp_profile="code",
            )
            self.assertIn("--dangerously-skip-permissions", cmd_agy)
            self.assertIn("--sandbox", cmd_agy)
            self.assertEqual(cmd_agy[cmd_agy.index("--output-format") + 1], "stream-json")

            cmd_c0, _, _ = rre.build_backend_invocation(
                backend="claude",
                model="claude-sonnet-5-5",
                arm="arm0_diff_only",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "c0",
            )
            self.assertEqual(cmd_c0[cmd_c0.index("--tools") + 1], "")
            self.assertNotIn("--allowedTools", cmd_c0)

            cmd_c1, _, _ = rre.build_backend_invocation(
                backend="claude",
                model="claude-sonnet-5-5",
                arm="arm1_vanilla_agent",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "c1",
            )
            self.assertNotIn("mcp__treedb__*", cmd_c1[cmd_c1.index("--allowedTools") + 1])
            self.assertNotIn("Bash(git *)", cmd_c1[cmd_c1.index("--allowedTools") + 1])
            self.assertIn("Bash(git diff *)", cmd_c1[cmd_c1.index("--allowedTools") + 1])

            cmd_c2, _, _ = rre.build_backend_invocation(
                backend="claude",
                model="claude-sonnet-5-5",
                arm="arm2_treedb_base",
                workdir=repo_dir,
                prompt="review",
                td_path=td_path / "c2",
                mcp_url="http://127.0.0.1:19881/mcp",
                mcp_profile="code",
            )
            self.assertIn("mcp__treedb__*", cmd_c2[cmd_c2.index("--allowedTools") + 1])
            self.assertNotIn("Bash(git *)", cmd_c2[cmd_c2.index("--allowedTools") + 1])
            self.assertEqual(cmd_c2[cmd_c2.index("--output-format") + 1], "stream-json")
            self.assertIn("--verbose", cmd_c2)

        agy_stream = "\n".join(
            [
                json.dumps({"event": "init"}),
                json.dumps(
                    {
                        "event": "step_update",
                        "step_update": {
                            "step_type": "tool",
                            "state": "DONE",
                            "tool_name": "read_file",
                            "duration_seconds": 0.12,
                            "tool_info": {"name": "read_file", "parameters": {"Path": "/tmp/a.go"}},
                        },
                    }
                ),
                json.dumps(
                    {
                        "event": "step_update",
                        "step_update": {
                            "step_type": "tool",
                            "state": "DONE",
                            "tool_name": "call_mcp_tool",
                            "duration_seconds": 0.05,
                            "tool_info": {
                                "name": "call_mcp_tool",
                                "parameters": {"ServerName": "treedb", "ToolName": "find_symbol"},
                            },
                        },
                    }
                ),
                json.dumps(
                    {
                        "event": "result",
                        "result": {
                            "status": "SUCCESS",
                            "response": '{"summary":"ok","findings":[]}',
                            "duration_seconds": 4.2,
                            "num_turns": 1,
                            "usage": {"total_tokens": 5000, "input_tokens": 4500, "output_tokens": 500},
                        },
                    }
                ),
            ]
        )
        parsed_agy = rre._parse_agy_output(agy_stream, wall=4.5)
        self.assertTrue(parsed_agy["ok"])
        self.assertEqual(parsed_agy["mcp_tool_calls"], 1)
        self.assertEqual(parsed_agy["local_tool_calls"], 1)
        self.assertEqual([t["name"] for t in parsed_agy["tool_calls"]], ["read_file", "mcp__treedb__find_symbol"])

        claude_stream = "\n".join(
            [
                json.dumps(
                    {
                        "type": "assistant",
                        "message": {
                            "content": [
                                {"type": "tool_use", "name": "mcp__treedb__code_graph", "input": {"symbol": "Foo"}},
                                {"type": "tool_use", "name": "Read", "input": {"file_path": "a.go"}},
                            ]
                        },
                    }
                ),
                json.dumps(
                    {
                        "type": "result",
                        "is_error": False,
                        "result": '{"summary":"ok","findings":[]}',
                        "duration_ms": 3100,
                        "num_turns": 3,
                        "total_cost_usd": 0.05,
                        "usage": {"input_tokens": 1000, "cache_read_input_tokens": 2000, "output_tokens": 300},
                    }
                ),
            ]
        )
        parsed_c = rre._parse_claude_output(claude_stream, wall=3.2)
        self.assertTrue(parsed_c["ok"])
        self.assertEqual(parsed_c["mcp_tool_calls"], 1)
        self.assertEqual(parsed_c["local_tool_calls"], 1)
        self.assertEqual(parsed_c["total_tokens"], 3300)

        with tempfile.TemporaryDirectory() as td:
            p = rre.write_atif_trajectory(
                Path(td),
                "arm2_treedb_base",
                "task#2",
                {
                    "backend": "claude",
                    "model": "claude-sonnet-5-5",
                    "ok": True,
                    "findings": [],
                    "tool_calls": parsed_c["tool_calls"],
                    "mcp_tool_calls": parsed_c["mcp_tool_calls"],
                    "local_tool_calls": parsed_c["local_tool_calls"],
                },
                prompt_text="prompt",
                raw_response="{}",
            )
            doc = json.loads(Path(p).read_text(encoding="utf-8"))
            self.assertEqual(len(doc["steps"]), 3)
            self.assertEqual(doc["extra"]["mcp_tool_calls"], 1)
            self.assertEqual(doc["steps"][1]["tool_calls"][0]["function_name"], "mcp__treedb__code_graph")

    def test_cli_judge_repair_retry_and_concurrent_deterministic_order(self) -> None:
        from unittest import mock

        seen_prompts: list[str] = []
        replies = [
            '{"matches":[{"golden_idx":0,"candidate_idx":0},{"golden_idx":1,"candidate_idx":0}]}',
            '{"matches":[{"golden_idx":0,"candidate_idx":0}]}',
        ]

        def fake_raw(_backend: str, _model: str, prompt: str, _td: Path, _env: dict[str, str]) -> str:
            seen_prompts.append(prompt)
            return replies[len(seen_prompts) - 1]

        with mock.patch.object(jg, "_invoke_cli_judge_raw", side_effect=fake_raw):
            fn = jg.cli_judge_fn("claude", model="claude-sonnet-5-5", max_retries=2)
            matches = fn(
                "Fix race",
                [{"comment": "bug A"}, {"comment": "bug B"}],
                [{"file": "a.go", "line": 1, "title": "bug A+B", "explanation": "covers both"}],
            )
        self.assertEqual(matches, [(0, 0)])
        self.assertEqual(len(seen_prompts), 2)
        self.assertIn("duplicate judge match endpoint", seen_prompts[1])

        # Concurrent scoring must preserve deterministic task order and identical metrics.
        trials = [
            {
                "ok": True,
                "task": {
                    "task_id": f"pr-{i}",
                    "pr_title": f"PR {i}",
                    "is_clean": False,
                    "golden_comments": [{"comment": f"race bug {i} in cache", "category": "bug"}],
                },
                "findings": [
                    {
                        "file": f"pkg/f{i}.go",
                        "line": i + 1,
                        "severity": "high",
                        "category": "bug",
                        "title": f"race bug {i} in cache",
                        "explanation": f"race bug {i} in cache handler",
                    }
                ]
                if i % 2 == 0
                else [],
                "citation_check": {"total_findings": 1 if i % 2 == 0 else 0, "grounded_count": 1 if i % 2 == 0 else 0},
                "total_tokens": 1000 * (i + 1),
                "num_turns": 2,
                "wall_seconds": 5.0,
            }
            for i in range(6)
        ]
        seq = jg.score_arm_trials(trials, lambda _t, g, c: jg.lexical_fallback_matcher(g, c), profile="core", concurrency=1)
        par = jg.score_arm_trials(trials, lambda _t, g, c: jg.lexical_fallback_matcher(g, c), profile="core", concurrency=4)
        self.assertEqual(seq, par)
        self.assertEqual([t["task_id"] for t in par["per_task"]], [f"pr-{i}" for i in range(6)])

    def test_normalize_category_missing_test_aliases(self) -> None:
        for raw in ("MISSING_TEST_PREDICTED_FAIL", "missing-test-predicted-fail", "MISSING_BOUNDARY_TEST", "missing boundary test"):
            self.assertEqual(jg.normalize_category(raw), "test_gap", raw)
        findings = jg.normalize_findings(
            {
                "findings": [
                    {
                        "file": "pkg/foo.go",
                        "line": 10,
                        "severity": "medium",
                        "category": "MISSING_TEST_PREDICTED_FAIL",
                        "title": "Missing rollover regression test",
                        "explanation": "Add test covering rollover fence failure path.",
                    },
                    {
                        "file": "pkg/bar.go",
                        "line": 20,
                        "severity": "low",
                        "category": "MISSING_BOUNDARY_TEST",
                        "title": "Missing boundary test",
                        "explanation": "Boundary value is untested.",
                    },
                ]
            }
        )
        self.assertEqual([f["category"] for f in findings], ["test_gap", "test_gap"])


if __name__ == "__main__":
    unittest.main()
