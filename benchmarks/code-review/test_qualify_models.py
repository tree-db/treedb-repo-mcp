#!/usr/bin/env python3
"""Offline unit tests for quota-bounded per-pass model/effort qualification (#545).

Zero LLM calls and zero network access required.
"""

from __future__ import annotations

import copy
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock

CODE_REVIEW_DIR = Path(__file__).resolve().parent
if str(CODE_REVIEW_DIR) not in sys.path:
    sys.path.insert(0, str(CODE_REVIEW_DIR))

import judge as jg  # noqa: E402
import prepare_corpus as pc  # noqa: E402
import qualify_models as qm  # noqa: E402
import run_review_eval as rre  # noqa: E402


def _make_sample_manifest(tmp_dir: Path, name: str = "qualify_n8.json", count: int = 4) -> Path:
    tasks = []
    for i in range(count):
        is_clean = i >= count // 2
        tasks.append(
            {
                "task_id": f"synth__demo__{i + 1}",
                "repo": "example/synth",
                "lang": "go",
                "pr_number": i + 1,
                "pr_title": f"Synth PR {i + 1}",
                "pr_url": f"https://github.com/example/synth/pull/{i + 1}",
                "base_sha": f"{i + 1:040x}",
                "head_sha": f"{i + 100:040x}",
                "is_clean": is_clean,
                "changed_lines": 50 if is_clean else 120,
                "qual_bucket": "clean_control" if is_clean else "hard_multifile",
                "fix_commit_shas": [] if is_clean else [f"{i + 200:040x}"],
                "golden_comments": []
                if is_clean
                else [
                    {
                        "comment": f"Cross-file fence dropped during rollover in pkg/state_{i}.go",
                        "severity": "High",
                        "category": "concurrency",
                        "file": f"pkg/state_{i}.go",
                        "cross_file": True,
                    }
                ],
            }
        )
    path = tmp_dir / name
    path.write_text(
        json.dumps(
            {
                "schema_version": "1.0",
                "manifest_name": path.stem,
                "count": len(tasks),
                "tasks": tasks,
            }
        ),
        encoding="utf-8",
    )
    return path


class TestQualifyManifestAndArms(unittest.TestCase):
    def test_qualify_n8_registered_and_valid(self) -> None:
        self.assertIn("qualify_n8", pc.EXPECTED_MANIFEST_FILES)
        summary = pc.validate_manifests(pc.DEFAULT_MANIFESTS_DIR)
        self.assertEqual(summary["qualify_n8"], 8)
        self.assertEqual(summary["qualify_n8_hard"], 3)
        self.assertEqual(summary["qualify_n8_clean"], 3)
        self.assertEqual(summary["qualify_n8_claim_gap"], 2)
        self.assertGreaterEqual(summary["qualify_n8_golden_comments"], 10)

        manifest = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        tids = {t["task_id"] for t in manifest["tasks"]}
        self.assertIn("qual_hard__treedb__462", tids)

        # Every task in qualify_n8.json carries positive integer independent Pass 1 expectations.
        self.assertEqual(len(manifest["tasks"]), 8)
        complete_trials = []
        for t in manifest["tasks"]:
            el = t.get("expected_layers_total")
            ec = t.get("expected_claims_total")
            self.assertIsInstance(el, int)
            self.assertNotIsInstance(el, bool)
            self.assertGreaterEqual(el, 1)
            self.assertIsInstance(ec, int)
            self.assertNotIsInstance(ec, bool)
            self.assertGreaterEqual(ec, 1)
            complete_trials.append(
                {
                    "task": dict(t),
                    "arm": "arm6_layered_ci_complement",
                    "model": "model-q8-p1",
                    "reasoning_effort": "medium",
                    "ok": True,
                    "wall_seconds": 5.0,
                    "total_tokens": 5000,
                    "findings": [],
                    "pass1": {
                        "valid_json": True,
                        "change_layers": [f"layer-{i}" for i in range(el)],
                        "layers_covered": el,
                        "claim_ledger": [f"claim-{i}" for i in range(ec)],
                        "claims_covered": ec,
                    },
                }
            )
        rep = qm.score_qualification_trials(complete_trials, manifest=manifest)
        p1 = rep["scorecard"][0]["pass1"]
        self.assertIsNotNone(p1["layer_coverage"])
        self.assertIsNotNone(p1["claim_coverage"])
        self.assertAlmostEqual(p1["layer_coverage"], 1.0)
        self.assertAlmostEqual(p1["claim_coverage"], 1.0)
        self.assertEqual(p1["status"], qm.STATUS_QUALIFIED)

    def test_mutated_qualify_n8_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_manifest_test_") as td:
            mdir = Path(td) / "manifests"
            shutil.copytree(pc.DEFAULT_MANIFESTS_DIR, mdir)
            qpath = mdir / "qualify_n8.json"
            orig = json.loads(qpath.read_text(encoding="utf-8"))

            bad_bucket = copy.deepcopy(orig)
            bad_bucket["tasks"][0]["qual_bucket"] = "bogus"
            qpath.write_text(json.dumps(bad_bucket), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)

            bad_clean = copy.deepcopy(orig)
            for t in bad_clean["tasks"]:
                if t["qual_bucket"] == "clean_control":
                    t["changed_lines"] = 5
                    break
            qpath.write_text(json.dumps(bad_clean), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)

            bad_hard = copy.deepcopy(orig)
            for t in bad_hard["tasks"]:
                if t["qual_bucket"] == "hard_multifile":
                    t["fix_commit_shas"] = []
                    break
            qpath.write_text(json.dumps(bad_hard), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)

            for exp_field in ("expected_layers_total", "expected_claims_total"):
                for bad_val in (None, 0, -1, True):
                    bad_exp = copy.deepcopy(orig)
                    if bad_val is None:
                        bad_exp["tasks"][0].pop(exp_field, None)
                    else:
                        bad_exp["tasks"][0][exp_field] = bad_val
                    qpath.write_text(json.dumps(bad_exp), encoding="utf-8")
                    with self.assertRaises(pc.CorpusError, msg=f"{exp_field}={bad_val!r}"):
                        pc.validate_manifests(mdir)

    def test_arm6_and_arm7_definitions_preserve_existing_arms(self) -> None:
        for existing in (
            "arm0_diff_only",
            "arm1_vanilla_agent",
            "arm2_treedb_base",
            "arm3_treedb_skill",
            "arm4_treedb_review_v2",
            "arm5_review_memory",
            "arm5_static_claude_md",
        ):
            self.assertIn(existing, rre.VALID_ARMS)

        for new_arm in ("arm6_layered_ci_complement", "arm7_with_go_vet"):
            self.assertIn(new_arm, rre.VALID_ARMS)
            self.assertIn(new_arm, rre.TREEDB_ARMS)
            self.assertIn(new_arm, rre.V2_REVIEW_ARMS)

        task = {
            "task_id": "qual_hard__treedb__462",
            "repo": "tree-db/treedb",
            "pr_title": "perf(collections): pendingTextBackfill",
            "base_sha": "6" * 40,
            "head_sha": "8" * 40,
        }
        p6 = rre.build_review_prompt(task, "arm6_layered_ci_complement", "diff --git a/x b/x")
        p7 = rre.build_review_prompt(task, "arm7_with_go_vet", "diff --git a/x b/x")
        p4 = rre.build_review_prompt(task, "arm4_treedb_review_v2", "diff --git a/x b/x")

        self.assertIn("Pass 1", p6)
        self.assertIn("Pass 2", p6)
        self.assertIn("Pass 3", p6)
        self.assertIn("MISSING_TEST_PREDICTED_FAIL", p6)
        self.assertIn("never run", p6.lower())
        self.assertNotIn("go vet", p6.lower())
        self.assertIn("go vet", p7.lower())
        self.assertNotIn("MISSING_TEST_PREDICTED_FAIL", p4)

        # Layered pass telemetry schema is requested on arm6/arm7 only (arm0..arm5 untouched).
        for layered_prompt in (p6, p7):
            self.assertIn('"pass1"', layered_prompt)
            self.assertIn('"pass2"', layered_prompt)
            self.assertIn('"pass3"', layered_prompt)
            self.assertIn('"change_layers"', layered_prompt)
            self.assertIn('"defender_skipped"', layered_prompt)
        for non_layered_arm in (
            "arm0_diff_only",
            "arm1_vanilla_agent",
            "arm2_treedb_base",
            "arm3_treedb_skill",
            "arm4_treedb_review_v2",
            "arm5_review_memory",
            "arm5_static_claude_md",
        ):
            p_other = rre.build_review_prompt(task, non_layered_arm, "diff --git a/x b/x")
            self.assertNotIn('"pass1"', p_other)
            self.assertNotIn('"change_layers"', p_other)
            self.assertNotIn('"defender_skipped"', p_other)

    def test_run_single_trial_persists_layered_pass_telemetry_only_for_layered_arms(self) -> None:
        task = {
            "task_id": "qual_hard__treedb__462",
            "repo": "tree-db/treedb",
            "pr_title": "perf(collections): pendingTextBackfill",
            "base_sha": "6" * 40,
            "head_sha": "8" * 40,
            "is_clean": False,
            "golden_comments": [],
        }
        raw_reply = json.dumps(
            {
                "summary": "Found rollover fence bug.",
                "findings": [
                    {
                        "file": "collections/native_domain_rollover.go",
                        "line": 22,
                        "severity": "High",
                        "category": "concurrency",
                        "title": "pendingTextBackfill dropped across rollover",
                        "explanation": "prepareNativeEngineRollover fails to preserve pendingTextBackfill",
                        "evidence_symbols": ["prepareNativeEngineRollover"],
                    }
                ],
                "pass1": {
                    "change_layers": ["rollover: preserves fence", "text_search: readview"],
                    "layers_total": 2,
                    "layers_covered": 2,
                    "claim_ledger": ["zero-lock fence holds across rollover"],
                    "claims_total": 1,
                    "claims_covered": 1,
                },
                "pass2": {
                    "failure_modes_checked": ["failure_containment", "liveness"],
                    "tokens": 6400,
                },
                "pass3": {
                    "draft_findings": 2,
                    "kept_findings": 1,
                    "disproved_findings": 1,
                    "false_positive_drafts": 1,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 1,
                    "true_positive_kept": 1,
                    "defender_skipped": False,
                },
            }
        )
        fake_res = {
            "ok": True,
            "error": "",
            "raw_text": raw_reply,
            "wall_seconds": 3.5,
            "total_tokens": 12000,
            "input_tokens": 10000,
            "output_tokens": 2000,
            "num_turns": 3,
            "cost_usd": 0.12,
            "tool_calls": [],
            "mcp_tool_calls": 2,
            "local_tool_calls": 0,
        }

        class FakeDaemon:
            def __init__(self, *args, **kwargs):
                self.url = "http://127.0.0.1:0/mcp"

            def start(self, server_profile: str = "") -> None:
                pass

            def assert_review_v2_capabilities(self) -> None:
                pass

            def seed_memories(self, memories) -> None:
                pass

            def stop(self) -> None:
                pass

        with tempfile.TemporaryDirectory(prefix="qual_pass_tel_") as td:
            td_path = Path(td)
            repos_dir = td_path / "repos"
            (repos_dir / task["task_id"]).mkdir(parents=True)
            traj_dir = td_path / "traj"
            with (
                mock.patch.object(rre, "create_cutoff_repo"),
                mock.patch.object(rre, "get_bounded_diff", return_value="diff --git a/x b/x"),
                mock.patch.object(rre, "LocalReviewMCPDaemon", FakeDaemon),
                mock.patch.object(rre, "run_backend_cli", return_value=fake_res),
                mock.patch.object(
                    rre.jg,
                    "verify_citations_at_commit",
                    return_value={"total_findings": 1, "grounded_count": 1, "grounded_citation_rate": 1.0},
                ),
            ):
                t6 = rre.run_single_trial(
                    task=task,
                    arm="arm6_layered_ci_complement",
                    backend="codex",
                    model="gpt-6.2-medium",
                    repos_dir=repos_dir,
                    treedb_bin="treedb-repo-mcp",
                    traj_dir=traj_dir,
                    timeout_s=30,
                )
                self.assertIn("pass1", t6)
                self.assertIn("pass2", t6)
                self.assertIn("pass3", t6)
                self.assertTrue(t6["pass1"]["valid_json"])
                self.assertEqual(len(t6["pass1"]["change_layers"]), 2)
                self.assertEqual(t6["pass2"]["tokens"], 6400)
                self.assertEqual(t6["pass3"]["disproved_findings"], 1)
                self.assertEqual(t6["pass3"]["false_positive_drafts"], 1)

                # Non-layered arm does not serialize pass1/pass2/pass3 telemetry.
                t4 = rre.run_single_trial(
                    task=task,
                    arm="arm4_treedb_review_v2",
                    backend="codex",
                    model="gpt-6.2-medium",
                    repos_dir=repos_dir,
                    treedb_bin="treedb-repo-mcp",
                    traj_dir=traj_dir,
                    timeout_s=30,
                )
                self.assertNotIn("pass1", t4)
                self.assertNotIn("pass2", t4)
                self.assertNotIn("pass3", t4)

                # Malformed findings structure forces pass1.valid_json=False.
                bad_reply = json.dumps(
                    {
                        "summary": "bad",
                        "findings": "not-a-list",
                        "pass1": {"valid_json": True, "change_layers": ["x"]},
                    }
                )
                with mock.patch.object(
                    rre,
                    "run_backend_cli",
                    return_value={**fake_res, "raw_text": bad_reply},
                ):
                    t_bad = rre.run_single_trial(
                        task=task,
                        arm="arm7_with_go_vet",
                        backend="codex",
                        model="gpt-6.2-medium",
                        repos_dir=repos_dir,
                        treedb_bin="treedb-repo-mcp",
                        traj_dir=traj_dir,
                        timeout_s=30,
                    )
                self.assertFalse(t_bad["ok"])
                self.assertFalse(t_bad["pass1"]["valid_json"])

            # Verify runner-produced pass telemetry flows straight into qualify_models scorecard.
            # Supply independent manifest expectations for Pass 1 coverage (4k9).
            clean_task = {
                **task,
                "task_id": "clean_1",
                "is_clean": True,
                "golden_comments": [],
                "expected_layers_total": 2,
                "expected_claims_total": 1,
            }
            bug_task_expected = {
                **task,
                "expected_layers_total": 2,
                "expected_claims_total": 1,
            }
            clean_trial = {
                **t6,
                "attempt_id": "synth-clean-attempt-1",
                "task": clean_task,
                "findings": [],
                "pass3": {
                    "draft_findings": 0,
                    "kept_findings": 0,
                    "disproved_findings": 0,
                    "defender_skipped": True,
                },
            }
            report = qm.score_qualification_trials(
                [t6, clean_trial],
                manifest={"manifest_name": "synth_expected", "tasks": [bug_task_expected, clean_task]},
            )
            row = report["scorecard"][0]
            self.assertEqual(row["pass1"]["status"], "QUALIFIED")
            self.assertAlmostEqual(row["pass1"]["layer_coverage"], 1.0)
            self.assertAlmostEqual(row["pass1"]["claim_coverage"], 1.0)
            self.assertEqual(row["pass2"]["pass2_tokens"], 12800)
            self.assertAlmostEqual(row["pass3"]["clean_pr_zero_cost_skip_rate"], 1.0)
            self.assertAlmostEqual(row["pass3"]["fp_suppression_rate"], 1.0)
            self.assertAlmostEqual(row["pass3"]["tp_preservation_rate"], 1.0)


class TestQuotaGuardrailsAndResume(unittest.TestCase):
    def test_dry_run_makes_zero_calls_and_prints_plan(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_dry_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=4)
            out_path = td_path / "out.json"
            buf = io.StringIO()
            with mock.patch.object(rre, "run_single_trial") as mocked, redirect_stdout(buf):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement,arm7_with_go_vet",
                        "--backend",
                        "codex",
                        "--model",
                        "gpt-6.2-medium",
                        "--reasoning-effort",
                        "medium",
                        "--max-prs",
                        "3",
                        "--max-total-tokens",
                        "200000",
                        "--max-cost-usd",
                        "12.50",
                        "--dry-run",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 0)
            mocked.assert_not_called()
            self.assertFalse(out_path.exists())
            out = buf.getvalue()
            self.assertIn("DRY RUN", out)
            self.assertIn("planned_trials=6", out)
            self.assertIn("estimated_token_ceiling=", out)
            self.assertIn("estimated_cost_ceiling_usd=", out)

    def test_max_prs_defaults_to_8_for_qualify_manifest(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_maxprs_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, name="qualify_big.json", count=10)
            buf = io.StringIO()
            with mock.patch.object(rre, "run_single_trial") as mocked, redirect_stdout(buf):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--dry-run",
                        "--out",
                        str(td_path / "out.json"),
                    ]
                )
            self.assertEqual(rc, 0)
            mocked.assert_not_called()
            self.assertIn("planned_trials=8", buf.getvalue())

    def test_max_total_tokens_hard_stop_before_next_trial(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_tokcap_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=4)
            out_path = td_path / "out.json"
            calls: list[str] = []

            def fake_trial(**kwargs):
                tid = kwargs["task"]["task_id"]
                calls.append(tid)
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": kwargs.get("runner_bin", ""),
                    "reasoning_effort": kwargs.get("reasoning_effort", ""),
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": True,
                    "error": "",
                    "summary": "ok",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 1.0,
                    "total_tokens": 6000,
                    "input_tokens": 5000,
                    "output_tokens": 1000,
                    "cost_usd": 0.0,
                    "num_turns": 2,
                }

            buf = io.StringIO()
            with mock.patch.object(rre, "run_single_trial", side_effect=fake_trial), redirect_stdout(buf):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "10000",
                        "--concurrency",
                        "4",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 3)
            # Trial 1 (6k < 10k), Trial 2 (12k >= 10k) -> stops before Trial 3!
            self.assertEqual(len(calls), 2)
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertTrue(saved["budget_summary"]["budget_stopped"])
            self.assertEqual(saved["budget_summary"]["total_tokens"], 12000)
            self.assertIn("max_total_tokens", saved["budget_summary"]["budget_stop_reason"])

    def test_max_cost_usd_fail_closed_for_unknown_model(self) -> None:
        self.assertGreater(rre.estimate_trial_cost_usd("mystery-future-model-99", 100_000, 10_000), 0.0)
        with tempfile.TemporaryDirectory(prefix="qual_costcap_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=4)
            out_path = td_path / "out.json"
            calls: list[str] = []

            def fake_trial(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": kwargs.get("runner_bin", ""),
                    "reasoning_effort": kwargs.get("reasoning_effort", ""),
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": True,
                    "error": "",
                    "summary": "ok",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 1.0,
                    "total_tokens": 110_000,
                    "input_tokens": 100_000,
                    "output_tokens": 10_000,
                    "cost_usd": 0.0,
                    "num_turns": 2,
                }

            buf = io.StringIO()
            with mock.patch.object(rre, "run_single_trial", side_effect=fake_trial), redirect_stdout(buf):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "mystery-future-model-99",
                        "--max-cost-usd",
                        "0.50",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 3)
            self.assertEqual(len(calls), 1)
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertTrue(saved["budget_summary"]["budget_stopped"])
            self.assertIn("max_cost_usd", saved["budget_summary"]["budget_stop_reason"])

    def test_resume_fingerprint_skips_matching_and_invalidates_effort_change(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_resume_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            out_path = td_path / "out.json"
            fake_bin = td_path / "treedb-repo-mcp"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fp = rre.treedb_bin_fingerprint(str(fake_bin))

            cached_trial = {
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "backend": "codex",
                "model": "gpt-6.2-medium",
                "runner_bin": "",
                "reasoning_effort": "medium",
                "prompt_fp": rre.prompt_template_fingerprint("arm6_layered_ci_complement"),
                "treedb_bin_fp": fp,
                "ok": True,
                "error": "",
                "summary": "cached",
                "findings": [],
                "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                "wall_seconds": 1.0,
                "total_tokens": 5000,
                "input_tokens": 4000,
                "output_tokens": 1000,
                "cost_usd": 0.05,
                "num_turns": 2,
            }
            out_path.write_text(
                json.dumps(
                    {
                        "manifest": str(manifest_path),
                        "backend": "codex",
                        "model": "gpt-6.2-medium",
                        "reasoning_effort": "medium",
                        "arms": {"arm6_layered_ci_complement": [cached_trial]},
                    }
                ),
                encoding="utf-8",
            )

            called_ids: list[str] = []

            def fake_trial(**kwargs):
                called_ids.append(kwargs["task"]["task_id"])
                return {
                    **cached_trial,
                    "task": kwargs["task"],
                    "reasoning_effort": kwargs.get("reasoning_effort", ""),
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=fake_trial), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--treedb-bin",
                        str(fake_bin),
                        "--backend",
                        "codex",
                        "--model",
                        "gpt-6.2-medium",
                        "--reasoning-effort",
                        "medium",
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 0)
            self.assertEqual(called_ids, [manifest["tasks"][1]["task_id"]])

            # Changing effort invalidates cached fingerprint -> both tasks rerun.
            called_ids.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=fake_trial), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--treedb-bin",
                        str(fake_bin),
                        "--backend",
                        "codex",
                        "--model",
                        "gpt-6.2-medium",
                        "--reasoning-effort",
                        "high",
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 0)
            self.assertEqual(len(called_ids), 2)

    def test_unknown_usage_timeout_and_nonzero_exit_fail_closed(self) -> None:
        # 1. Timeout marks usage_unknown=True.
        class TimeoutProc:
            pid = 12345

            def __init__(self, *args, **kwargs):
                self._calls = 0

            def communicate(self, timeout=None):
                self._calls += 1
                if self._calls == 1:
                    raise rre.subprocess.TimeoutExpired(cmd=["codex"], timeout=timeout or 1)
                return ("", "")

        with (
            mock.patch.object(rre.subprocess, "Popen", TimeoutProc),
            mock.patch.object(rre.os, "killpg"),
        ):
            res = rre.run_backend_cli(
                backend="codex",
                model="gpt-6.2-medium",
                arm="arm6_layered_ci_complement",
                workdir=Path("."),
                prompt="hi",
                timeout_s=5,
            )
        self.assertFalse(res["ok"])
        self.assertTrue(res.get("usage_unknown"))
        self.assertEqual(res["total_tokens"], 0)

        # 2. Nonzero exit for agy/claude without usage marks usage_unknown=True;
        #    nonzero exit WITH usage preserves the reported tokens/cost.
        class ExitProc:
            returncode = 1
            pid = 12346

            def __init__(self, stdout: str, stderr: str):
                self._stdout = stdout
                self._stderr = stderr

            def communicate(self, timeout=None):
                return (self._stdout, self._stderr)

        with mock.patch.object(rre.subprocess, "Popen", return_value=ExitProc("", "boom")):
            res_agy_unk = rre.run_backend_cli(
                backend="agy", model="m", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_agy_unk["ok"])
        self.assertTrue(res_agy_unk.get("usage_unknown"))

        agy_stdout = json.dumps(
            {
                "event": "result",
                "result": {
                    "status": "ERROR",
                    "response": "",
                    "usage": {"total_tokens": 4200, "input_tokens": 3500, "output_tokens": 700},
                },
            }
        )
        with mock.patch.object(rre.subprocess, "Popen", return_value=ExitProc(agy_stdout, "boom")):
            res_agy_known = rre.run_backend_cli(
                backend="agy", model="m", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_agy_known["ok"])
        self.assertFalse(res_agy_known.get("usage_unknown"))
        self.assertEqual(res_agy_known["total_tokens"], 4200)

        claude_stdout = json.dumps(
            {
                "type": "result",
                "is_error": True,
                "result": "boom",
                "total_cost_usd": 0.25,
                "usage": {"input_tokens": 2000, "output_tokens": 500},
            }
        )
        with mock.patch.object(rre.subprocess, "Popen", return_value=ExitProc("", "boom")):
            res_cl_unk = rre.run_backend_cli(
                backend="claude", model="claude-sonnet-5-5", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_cl_unk["ok"])
        self.assertTrue(res_cl_unk.get("usage_unknown"))

        with mock.patch.object(rre.subprocess, "Popen", return_value=ExitProc(claude_stdout, "boom")):
            res_cl_known = rre.run_backend_cli(
                backend="claude", model="claude-sonnet-5-5", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_cl_known["ok"])
        self.assertFalse(res_cl_known.get("usage_unknown"))
        self.assertEqual(res_cl_known["total_tokens"], 2500)
        self.assertAlmostEqual(res_cl_known["cost_usd"], 0.25)

        # 3. Runner charges --est-tokens-per-trial reservation and triggers unknown_usage_stop.
        with tempfile.TemporaryDirectory(prefix="qual_unk_stop_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=4)
            out_path = td_path / "out.json"
            calls: list[str] = []

            def fake_timeout_trial(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": "",
                    "reasoning_effort": "",
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": False,
                    "error": "codex timed out after 240s",
                    "usage_unknown": True,
                    "summary": "",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 240.0,
                    "total_tokens": 0,
                    "input_tokens": 0,
                    "output_tokens": 0,
                    "cost_usd": 0.0,
                    "num_turns": 0,
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=fake_timeout_trial), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "200000",
                        "--max-cost-usd",
                        "20.0",
                        "--est-tokens-per-trial",
                        "50000",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(len(calls), 1)
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            bs = saved["budget_summary"]
            self.assertTrue(bs["budget_stopped"])
            self.assertIn("unknown_usage_stop", bs["budget_stop_reason"])
            self.assertEqual(bs["unknown_usage_trials"], 1)
            self.assertEqual(bs["reserved_tokens"], 50000)
            self.assertEqual(bs["spent_tokens"], 50000)
            self.assertEqual(bs["total_tokens"], 50000)
            self.assertGreater(bs["reserved_cost_usd"], 0.0)
            self.assertGreater(bs["spent_cost_usd"], 0.0)
            tr_saved = saved["arms"]["arm6_layered_ci_complement"][0]
            self.assertEqual(tr_saved["budget_charged_tokens"], 50000)
            self.assertGreater(tr_saved["budget_charged_cost_usd"], 0.0)


class TestQualifyModelsScorecard(unittest.TestCase):
    def _build_manifest_for_scoring(self) -> dict:
        return {
            "schema_version": "1.0",
            "manifest_name": "qual_score_test",
            "count": 2,
            "tasks": [
                {
                    "task_id": "bug_1",
                    "repo": "tree-db/treedb",
                    "lang": "go",
                    "pr_number": 462,
                    "is_clean": False,
                    "qual_bucket": "hard_multifile",
                    "expected_layers_total": 3,
                    "expected_claims_total": 2,
                    "golden_comments": [
                        {
                            "comment": "Preserve pendingTextBackfill across rollover in collections/native_domain_rollover.go",
                            "severity": "High",
                            "category": "concurrency",
                            "file": "collections/native_domain_rollover.go",
                            "cross_file": True,
                        },
                        {
                            "comment": "Fence OpenCollectionReadView before capturing pending roots in collections/native_text_search.go",
                            "severity": "High",
                            "category": "concurrency",
                            "file": "collections/native_text_search.go",
                            "cross_file": True,
                        },
                        {
                            "comment": "Missing regression test searching during rollover with unflushed primary rows",
                            "severity": "Medium",
                            "category": "test_gap",
                            "file": "collections/native_text_large_corpus_test.go",
                            "cross_file": True,
                        },
                        {
                            "comment": "Missing regression test verifying OpenCollectionReadView waits on pending backfill",
                            "severity": "Medium",
                            "category": "test_gap",
                            "file": "collections/native_text_readview_test.go",
                            "cross_file": True,
                        },
                    ],
                },
                {
                    "task_id": "clean_1",
                    "repo": "tree-db/treedb-repo-mcp",
                    "lang": "go",
                    "pr_number": 414,
                    "is_clean": True,
                    "changed_lines": 259,
                    "qual_bucket": "clean_control",
                    "expected_layers_total": 2,
                    "expected_claims_total": 1,
                    "golden_comments": [],
                },
            ],
        }

    def test_scorecard_classifies_qualified_borderline_and_not_qualified(self) -> None:
        manifest = self._build_manifest_for_scoring()
        raw_trials = [
            # Model A: QUALIFIED on Pass 1, Pass 2, Pass 3
            {
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "model": "model-a",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 12.0,
                "total_tokens": 18000,
                "input_tokens": 15000,
                "output_tokens": 3000,
                "cost_usd": 0.18,
                "pass1": {
                    "valid_json": True,
                    "change_layers": ["rollover", "text_search", "tests"],
                    "layers_covered": 3,
                    "layers_total": 3,
                    "claim_ledger": ["zero-lock fence", "exact-seal"],
                    "claims_covered": 2,
                    "claims_total": 2,
                },
                "findings": [
                    {
                        "file": "collections/native_domain_rollover.go",
                        "line": 22,
                        "severity": "High",
                        "category": "concurrency",
                        "title": "pendingTextBackfill dropped across rollover",
                        "explanation": "prepareNativeEngineRollover fails to preserve pendingTextBackfill",
                    },
                    {
                        "file": "collections/native_text_search.go",
                        "line": 76,
                        "severity": "High",
                        "category": "concurrency",
                        "title": "OpenCollectionReadView misses backfill fence",
                        "explanation": "Fence OpenCollectionReadView before capturing pending roots",
                    },
                    {
                        "file": "collections/native_text_large_corpus_test.go",
                        "line": 120,
                        "severity": "Medium",
                        "category": "MISSING_TEST_PREDICTED_FAIL",
                        "title": "Missing rollover search regression test",
                        "explanation": "No regression test searching during rollover with unflushed primary rows",
                    },
                    {
                        "file": "collections/native_text_readview_test.go",
                        "line": 40,
                        "severity": "Medium",
                        "category": "MISSING_TEST_PREDICTED_FAIL",
                        "title": "Missing readview backfill wait test",
                        "explanation": "Missing regression test verifying OpenCollectionReadView waits on pending backfill",
                    },
                ],
                "pass3": {
                    "draft_findings": 6,
                    "kept_findings": 4,
                    "disproved_findings": 2,
                    "false_positive_drafts": 2,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 4,
                    "true_positive_kept": 4,
                    "defender_skipped": False,
                },
            },
            {
                "task": manifest["tasks"][1],
                "arm": "arm6_layered_ci_complement",
                "model": "model-a",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 6.0,
                "total_tokens": 8000,
                "input_tokens": 7000,
                "output_tokens": 1000,
                "cost_usd": 0.08,
                "pass1": {
                    "valid_json": True,
                    "change_layers": ["telemetry", "tests"],
                    "layers_covered": 2,
                    "layers_total": 2,
                    "claim_ledger": ["p95 >= p50"],
                    "claims_covered": 1,
                    "claims_total": 1,
                },
                "findings": [],
                "pass3": {
                    "draft_findings": 0,
                    "kept_findings": 0,
                    "disproved_findings": 0,
                    "false_positive_drafts": 0,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 0,
                    "true_positive_kept": 0,
                    "defender_skipped": True,
                },
            },
            # Model B: BORDERLINE across passes
            {
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "model": "model-b",
                "reasoning_effort": "low",
                "ok": True,
                "wall_seconds": 9.0,
                "total_tokens": 22000,
                "input_tokens": 20000,
                "output_tokens": 2000,
                "cost_usd": 0.06,
                "findings": [
                    {
                        "file": "collections/native_domain_rollover.go",
                        "line": 22,
                        "severity": "High",
                        "category": "concurrency",
                        "title": "pendingTextBackfill dropped across rollover",
                        "explanation": "prepareNativeEngineRollover fails to preserve pendingTextBackfill",
                    },
                    {
                        "file": "collections/native_text_large_corpus_test.go",
                        "line": 120,
                        "severity": "Medium",
                        "category": "MISSING_TEST_PREDICTED_FAIL",
                        "title": "Missing rollover search regression test",
                        "explanation": "No regression test searching during rollover with unflushed primary rows",
                    },
                ],
                "pass3": {
                    "draft_findings": 3,
                    "kept_findings": 2,
                    "disproved_findings": 1,
                    "false_positive_drafts": 2,
                    "false_positive_kept": 1,
                    "true_positive_drafts": 1,
                    "true_positive_kept": 1,
                    "defender_skipped": False,
                },
            },
            {
                "task": manifest["tasks"][1],
                "arm": "arm6_layered_ci_complement",
                "model": "model-b",
                "reasoning_effort": "low",
                "ok": True,
                "wall_seconds": 5.0,
                "total_tokens": 12000,
                "input_tokens": 11000,
                "output_tokens": 1000,
                "cost_usd": 0.04,
                "findings": [],
                "pass3": {
                    "draft_findings": 0,
                    "kept_findings": 0,
                    "disproved_findings": 0,
                    "false_positive_drafts": 0,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 0,
                    "true_positive_kept": 0,
                    "defender_skipped": True,
                },
            },
            # Model C: NOT_QUALIFIED on all passes
            {
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "model": "model-c",
                "reasoning_effort": "low",
                "ok": False,
                "error": "malformed review JSON response",
                "wall_seconds": 20.0,
                "total_tokens": 45000,
                "input_tokens": 40000,
                "output_tokens": 5000,
                "cost_usd": 0.12,
                "findings": [],
            },
            {
                "task": manifest["tasks"][1],
                "arm": "arm6_layered_ci_complement",
                "model": "model-c",
                "reasoning_effort": "low",
                "ok": True,
                "wall_seconds": 15.0,
                "total_tokens": 35000,
                "input_tokens": 32000,
                "output_tokens": 3000,
                "cost_usd": 0.10,
                "findings": [
                    {
                        "file": "internal/telemetry/pct.go",
                        "line": 10,
                        "severity": "Medium",
                        "category": "bug",
                        "title": "Speculative false positive",
                        "explanation": "Bogus claim on clean PR",
                    }
                ],
                "pass3": {
                    "draft_findings": 1,
                    "kept_findings": 1,
                    "disproved_findings": 0,
                    "false_positive_drafts": 1,
                    "false_positive_kept": 1,
                    "true_positive_drafts": 0,
                    "true_positive_kept": 0,
                    "defender_skipped": False,
                },
            },
        ]

        report = qm.score_qualification_trials(raw_trials, manifest=manifest)
        by_key = {(r["model"], r["effort"]): r for r in report["scorecard"]}

        a = by_key[("model-a", "medium")]
        self.assertEqual(a["pass1"]["status"], "QUALIFIED")
        self.assertEqual(a["pass2"]["status"], "QUALIFIED")
        self.assertEqual(a["pass3"]["status"], "QUALIFIED")
        self.assertAlmostEqual(a["pass2"]["cross_file_recall"], 1.0)
        self.assertAlmostEqual(a["pass2"]["missing_test_recall"], 1.0)
        self.assertAlmostEqual(a["pass3"]["fp_suppression_rate"], 1.0)
        self.assertAlmostEqual(a["pass3"]["clean_pr_fp_rate"], 0.0)
        self.assertAlmostEqual(a["pass3"]["clean_pr_zero_cost_skip_rate"], 1.0)
        self.assertAlmostEqual(a["pass3"]["tp_preservation_rate"], 1.0)

        b = by_key[("model-b", "low")]
        self.assertEqual(b["pass1"]["status"], "BORDERLINE")
        self.assertEqual(b["pass2"]["status"], "BORDERLINE")
        self.assertEqual(b["pass3"]["status"], "BORDERLINE")

        c = by_key[("model-c", "low")]
        self.assertEqual(c["pass1"]["status"], "NOT_QUALIFIED")
        self.assertEqual(c["pass2"]["status"], "NOT_QUALIFIED")
        self.assertEqual(c["pass3"]["status"], "NOT_QUALIFIED")

        md = qm.render_markdown_report(report)
        self.assertIn("QUALIFIED", md)
        self.assertIn("BORDERLINE", md)
        self.assertIn("NOT_QUALIFIED", md)
        self.assertIn("model-a", md)
        self.assertIn("Budget Summary", md)

    def test_unrelated_same_file_finding_does_not_match_golden(self) -> None:
        manifest = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        task_462 = next(t for t in manifest["tasks"] if t["task_id"] == "qual_hard__treedb__462")

        # Exact regression case from Codex review: unrelated finding in the same file
        # sharing only generic stop/domain words ("the", "collection", "error").
        unrelated_findings = [
            {
                "file": "collections/native_domain_rollover.go",
                "line": 12,
                "severity": "Medium",
                "category": "bug",
                "title": "Reject empty collection names",
                "explanation": "Return an error when the collection name is empty.",
            },
            {
                "file": "collections/native_text_large_corpus_test.go",
                "line": 5,
                "severity": "Medium",
                "category": "MISSING_TEST_PREDICTED_FAIL",
                "title": "Missing regression test",
                "explanation": "Add a unit test for this file.",
            },
        ]
        matched, mode = qm._match_goldens_for_trial(task_462["golden_comments"], unrelated_findings)
        self.assertEqual(mode, "deterministic_lexical")
        self.assertEqual(matched, set())

        # Genuine defect-specific finding referencing the target identifier DOES match golden 0.
        real_findings = [
            {
                "file": "collections/native_domain_rollover.go",
                "line": 22,
                "severity": "High",
                "category": "concurrency",
                "title": "pendingTextBackfill fence dropped during rollover",
                "explanation": "prepareNativeEngineRollover does not copy pendingTextBackfill to the replacement collection.",
                "evidence_symbols": ["prepareNativeEngineRollover"],
            }
        ]
        matched_real, _ = qm._match_goldens_for_trial(task_462["golden_comments"], real_findings)
        self.assertEqual(matched_real, {0})

    def test_pass1_requires_both_layer_and_claim_coverage_for_qualified(self) -> None:
        manifest = self._build_manifest_for_scoring()
        base = {
            "task": manifest["tasks"][0],
            "arm": "arm6_layered_ci_complement",
            "model": "model-p1",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 5.0,
            "total_tokens": 5000,
            "input_tokens": 4000,
            "output_tokens": 1000,
            "findings": [],
        }

        # Layers present, claim telemetry omitted -> claim_coverage is None -> BORDERLINE, not QUALIFIED.
        only_layers_manifest = copy.deepcopy(manifest)
        only_layers_manifest["tasks"][0]["expected_layers_total"] = 1
        only_layers = {
            **base,
            "pass1": {"valid_json": True, "change_layers": ["layer_a"], "layers_total": 1, "layers_covered": 1},
        }
        rep_layers = qm.score_qualification_trials([only_layers], manifest=only_layers_manifest)
        p1_layers = rep_layers["scorecard"][0]["pass1"]
        self.assertEqual(p1_layers["layer_coverage"], 1.0)
        self.assertIsNone(p1_layers["claim_coverage"])
        self.assertEqual(p1_layers["status"], "BORDERLINE")
        self.assertIn("missing pass1 claim telemetry", p1_layers["notes"])

        # Claims present, layer telemetry omitted -> layer_coverage is None -> BORDERLINE, not QUALIFIED.
        only_claims_manifest = copy.deepcopy(manifest)
        only_claims_manifest["tasks"][0]["expected_claims_total"] = 1
        only_claims = {
            **base,
            "pass1": {"valid_json": True, "claim_ledger": ["claim_a"], "claims_total": 1, "claims_covered": 1},
        }
        rep_claims = qm.score_qualification_trials([only_claims], manifest=only_claims_manifest)
        p1_claims = rep_claims["scorecard"][0]["pass1"]
        self.assertIsNone(p1_claims["layer_coverage"])
        self.assertEqual(p1_claims["claim_coverage"], 1.0)
        self.assertEqual(p1_claims["status"], "BORDERLINE")
        self.assertIn("missing pass1 layer telemetry", p1_claims["notes"])

    def test_layered_schema_includes_defender_counts_consumed_by_scorer(self) -> None:
        required_keys = (
            "false_positive_drafts",
            "false_positive_kept",
            "true_positive_drafts",
            "true_positive_kept",
        )
        for key in required_keys:
            self.assertIn(f'"{key}"', rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS)

        # Ensure the example JSON object inside LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS parses cleanly
        # and supplies the exact Pass 1 coverage and Pass 3 Defender fields consumed by score_qualification_trials().
        start = rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS.index("{")
        end = rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS.rindex("}") + 1
        example = json.loads(rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS[start:end])
        for key in ("layers_total", "layers_covered", "claims_total", "claims_covered"):
            self.assertIn(key, example["pass1"])
            self.assertIsInstance(example["pass1"][key], int)
        for key in required_keys:
            self.assertIn(key, example["pass3"])
            self.assertIsInstance(example["pass3"][key], int)
        self.assertIn("draft_findings", rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS)
        self.assertNotIn(
            'return `"findings": []` and set `"defender_skipped": true`',
            rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS,
        )

    def test_missing_pass1_telemetry_reduces_coverage_and_failed_clean_controls_excluded(self) -> None:
        manifest = self._build_manifest_for_scoring()
        manifest["tasks"][0]["expected_layers_total"] = 1
        manifest["tasks"][0]["expected_claims_total"] = 1
        trials = [
            {
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "model": "model-gap",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 6.0,
                "total_tokens": 6000,
                "findings": [],
                "pass1": {
                    "valid_json": True,
                    "change_layers": ["layer_a"],
                    "layers_total": 1,
                    "layers_covered": 1,
                    "claim_ledger": ["claim_a"],
                    "claims_total": 1,
                    "claims_covered": 1,
                },
            },
            {
                # Second trial omits pass1 telemetry entirely -> dilutes coverage to 0.5.
                # Also a clean control that failed (ok=False) -> must NOT count as clean-PR evidence.
                "task": manifest["tasks"][1],
                "arm": "arm6_layered_ci_complement",
                "model": "model-gap",
                "reasoning_effort": "medium",
                "ok": False,
                "error": "timeout",
                "wall_seconds": 30.0,
                "total_tokens": 0,
                "findings": [],
                "pass3": {"defender_skipped": True, "draft_findings": 0},
            },
        ]
        rep = qm.score_qualification_trials(trials, manifest=manifest)
        row = rep["scorecard"][0]
        self.assertAlmostEqual(row["pass1"]["layer_coverage"], 0.5)
        self.assertAlmostEqual(row["pass1"]["claim_coverage"], 0.5)
        self.assertNotEqual(row["pass1"]["status"], "QUALIFIED")
        self.assertEqual(row["pass3"]["clean_pr_total"], 0)
        self.assertEqual(row["pass3"]["clean_pr_failed_count"], 1)
        self.assertIsNone(row["pass3"]["clean_pr_fp_rate"])
        self.assertIsNone(row["pass3"]["clean_pr_zero_cost_skip_rate"])
        self.assertEqual(rep["budget_summary"]["clean_prs_evaluated"], 0)
        self.assertEqual(rep["budget_summary"]["clean_prs_defender_skipped"], 0)

    def test_pass3_requires_both_defender_rates_for_qualified(self) -> None:
        thresholds = dict(qm.DEFAULT_THRESHOLDS["pass3"])

        status_missing_tp, notes_missing_tp = qm._classify_pass3(
            clean_pr_fp_rate=0.0,
            fp_suppression_rate=1.0,
            tp_preservation_rate=None,
            thresholds=thresholds,
        )
        self.assertEqual(status_missing_tp, qm.STATUS_BORDERLINE)
        self.assertTrue(any("tp_preservation_rate" in n for n in notes_missing_tp))

        status_missing_fp, notes_missing_fp = qm._classify_pass3(
            clean_pr_fp_rate=0.0,
            fp_suppression_rate=None,
            tp_preservation_rate=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(status_missing_fp, qm.STATUS_BORDERLINE)
        self.assertTrue(any("fp_suppression_rate" in n for n in notes_missing_fp))

        status_both, _ = qm._classify_pass3(
            clean_pr_fp_rate=0.0,
            fp_suppression_rate=1.0,
            tp_preservation_rate=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(status_both, qm.STATUS_QUALIFIED)

    def test_ordinary_bug_finding_cannot_match_test_gap_golden(self) -> None:
        manifest = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        task_462 = next(t for t in manifest["tasks"] if t["task_id"] == "qual_hard__treedb__462")
        desc = (
            "Concurrent SearchText during collection rollover with unflushed primary rows "
            "drops the collection-level pendingTextBackfill fence before text-v2 backfill "
            "materialization completes."
        )

        # Even on the test file with strong lexical overlap and shared identifiers,
        # an ordinary concurrency finding without test-gap evidence must NOT match golden 2.
        bug_on_test_file = [
            {
                "file": "collections/native_text_large_corpus_test.go",
                "line": 120,
                "severity": "High",
                "category": "concurrency",
                "title": "pendingTextBackfill fence dropped during rollover",
                "explanation": desc,
            }
        ]
        matched_test_file, _ = qm._match_goldens_for_trial(task_462["golden_comments"], bug_on_test_file)
        self.assertNotIn(2, matched_test_file)

        # On the production rollover file, the ordinary bug finding must NOT be consumed by golden 2.
        bug_on_prod_file = [
            {
                "file": "collections/native_domain_rollover.go",
                "line": 22,
                "severity": "High",
                "category": "concurrency",
                "title": "pendingTextBackfill fence dropped during rollover",
                "explanation": desc,
            }
        ]
        matched_prod, _ = qm._match_goldens_for_trial(task_462["golden_comments"], bug_on_prod_file)
        self.assertNotIn(2, matched_prod)
        self.assertEqual(matched_prod, {0})

        # A finding WITH explicit test-gap evidence DOES match golden 2.
        test_gap_finding = [
            {
                "file": "collections/native_text_large_corpus_test.go",
                "line": 120,
                "severity": "Medium",
                "category": "MISSING_TEST_PREDICTED_FAIL",
                "title": "Missing regression test for rollover pendingTextBackfill fence",
                "explanation": desc,
            }
        ]
        matched_gap, _ = qm._match_goldens_for_trial(task_462["golden_comments"], test_gap_finding)
        self.assertEqual(matched_gap, {2})

    def test_pass2_requires_both_cross_file_and_missing_test_recall_for_qualified(self) -> None:
        thresholds = dict(qm.DEFAULT_THRESHOLDS["pass2"])

        st_no_mtest, notes_no_mtest = qm._classify_pass2(
            cross_file_recall=1.0,
            missing_test_recall=None,
            overall_defect_recall=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(st_no_mtest, qm.STATUS_BORDERLINE)
        self.assertTrue(any("missing_test_recall" in n for n in notes_no_mtest))

        st_no_cross, notes_no_cross = qm._classify_pass2(
            cross_file_recall=None,
            missing_test_recall=1.0,
            overall_defect_recall=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(st_no_cross, qm.STATUS_BORDERLINE)
        self.assertTrue(any("cross_file_recall" in n for n in notes_no_cross))

        st_only_overall, notes_only_overall = qm._classify_pass2(
            cross_file_recall=None,
            missing_test_recall=None,
            overall_defect_recall=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(st_only_overall, qm.STATUS_BORDERLINE)
        self.assertTrue(any("cross_file_recall" in n and "missing_test_recall" in n for n in notes_only_overall))

        st_none, notes_none = qm._classify_pass2(
            cross_file_recall=None,
            missing_test_recall=None,
            overall_defect_recall=None,
            thresholds=thresholds,
        )
        self.assertEqual(st_none, qm.STATUS_NOT_QUALIFIED)
        self.assertTrue(any("no bug tasks" in n for n in notes_none))

        st_mtest_fail, notes_mtest_fail = qm._classify_pass2(
            cross_file_recall=None,
            missing_test_recall=0.0,
            overall_defect_recall=None,
            thresholds=thresholds,
        )
        self.assertEqual(st_mtest_fail, qm.STATUS_NOT_QUALIFIED)
        self.assertTrue(any("cross_file_recall" in n for n in notes_mtest_fail))
        self.assertTrue(any("missing_test_recall below borderline floor" in n for n in notes_mtest_fail))

        st_both, notes_both = qm._classify_pass2(
            cross_file_recall=1.0,
            missing_test_recall=1.0,
            overall_defect_recall=1.0,
            thresholds=thresholds,
        )
        self.assertEqual(st_both, qm.STATUS_QUALIFIED)
        self.assertEqual(notes_both, [])

        # Checked-in fresh_bug__treedb-repo-mcp__416 has cross-file goldens only (no test_gap golden).
        manifest = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        task_416 = next(t for t in manifest["tasks"] if t["task_id"] == "fresh_bug__treedb-repo-mcp__416")
        rep = qm.score_qualification_trials(
            [
                {
                    "task": task_416,
                    "arm": "arm6_layered_ci_complement",
                    "model": "model-p2",
                    "reasoning_effort": "medium",
                    "ok": True,
                    "wall_seconds": 5.0,
                    "total_tokens": 5000,
                    "findings": [],
                    "matched_golden_indices": [0, 1],
                }
            ],
            manifest=manifest,
        )
        p2 = rep["scorecard"][0]["pass2"]
        self.assertEqual(p2["cross_file_recall"], 1.0)
        self.assertIsNone(p2["missing_test_recall"])
        self.assertEqual(p2["status"], qm.STATUS_BORDERLINE)
        self.assertTrue(any("missing_test_recall" in n for n in p2["notes"]))

    def test_failed_bug_trial_excluded_from_pass3_defender_measurements(self) -> None:
        manifest = self._build_manifest_for_scoring()
        clean_trial = {
            "task": manifest["tasks"][1],
            "arm": "arm6_layered_ci_complement",
            "model": "model-p3-fail",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 4.0,
            "total_tokens": 4000,
            "findings": [],
            "pass3": {
                "defender_skipped": True,
                "draft_findings": 0,
                "kept_findings": 0,
            },
        }
        bug_trial = {
            "task": manifest["tasks"][0],
            "arm": "arm6_layered_ci_complement",
            "model": "model-p3-fail",
            "reasoning_effort": "medium",
            "ok": False,
            "error": "malformed findings",
            "wall_seconds": 10.0,
            "total_tokens": 10000,
            "findings": [],
            "pass3": {
                "draft_findings": 2,
                "kept_findings": 1,
                "disproved_findings": 1,
                "false_positive_drafts": 1,
                "false_positive_kept": 0,
                "true_positive_drafts": 1,
                "true_positive_kept": 1,
                "defender_skipped": False,
            },
        }

        rep_failed = qm.score_qualification_trials([clean_trial, bug_trial], manifest=manifest)
        p3_failed = rep_failed["scorecard"][0]["pass3"]
        self.assertEqual(p3_failed["clean_pr_fp_rate"], 0.0)
        self.assertIsNone(p3_failed["fp_suppression_rate"])
        self.assertIsNone(p3_failed["tp_preservation_rate"])
        self.assertEqual(p3_failed["status"], qm.STATUS_BORDERLINE)
        self.assertTrue(any("draft/kept telemetry" in n for n in p3_failed["notes"]))

        # Flipping the bug trial to ok=True with matching findings admits the Defender measurements -> QUALIFIED.
        rep_ok = qm.score_qualification_trials(
            [
                clean_trial,
                {
                    **bug_trial,
                    "ok": True,
                    "error": "",
                    "findings": [
                        {
                            "file": "collections/native_domain_rollover.go",
                            "line": 22,
                            "severity": "High",
                            "category": "concurrency",
                            "title": "pendingTextBackfill dropped across rollover",
                            "explanation": "prepareNativeEngineRollover fails to preserve pendingTextBackfill",
                        }
                    ],
                },
            ],
            manifest=manifest,
        )
        p3_ok = rep_ok["scorecard"][0]["pass3"]
        self.assertEqual(p3_ok["fp_suppression_rate"], 1.0)
        self.assertEqual(p3_ok["tp_preservation_rate"], 1.0)
        self.assertEqual(p3_ok["status"], qm.STATUS_QUALIFIED)

    def test_pass1_empty_or_bare_lists_cannot_fabricate_coverage(self) -> None:
        manifest = self._build_manifest_for_scoring()
        manifest_no_exp = copy.deepcopy(manifest)
        for t in manifest_no_exp["tasks"]:
            t.pop("expected_layers_total", None)
            t.pop("expected_claims_total", None)
        base = {
            "task": manifest_no_exp["tasks"][0],
            "arm": "arm6_layered_ci_complement",
            "model": "model-p1-cov",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 5.0,
            "total_tokens": 5000,
            "input_tokens": 4000,
            "output_tokens": 1000,
            "findings": [],
        }

        # Empty-string entries without denominators cannot produce coverage or QUALIFIED.
        empty_rep = qm.score_qualification_trials(
            [{**base, "pass1": {"valid_json": True, "change_layers": [""], "claim_ledger": [""]}}],
            manifest=manifest_no_exp,
        )
        p1_empty = empty_rep["scorecard"][0]["pass1"]
        self.assertIsNone(p1_empty["layer_coverage"])
        self.assertIsNone(p1_empty["claim_coverage"])
        self.assertNotEqual(p1_empty["status"], qm.STATUS_QUALIFIED)

        # Bare non-empty lists without manifest expectations yield None.
        bare_rep = qm.score_qualification_trials(
            [{**base, "pass1": {"valid_json": True, "change_layers": ["layer_a"], "claim_ledger": ["claim_a"]}}],
            manifest=manifest_no_exp,
        )
        p1_bare = bare_rep["scorecard"][0]["pass1"]
        self.assertIsNone(p1_bare["layer_coverage"])
        self.assertIsNone(p1_bare["claim_coverage"])
        self.assertNotEqual(p1_bare["status"], qm.STATUS_QUALIFIED)

        # Empty-content entries with manifest expectations are clamped to 0.0 valid entries.
        spoof_manifest = copy.deepcopy(manifest)
        spoof_manifest["tasks"][0]["expected_layers_total"] = 1
        spoof_manifest["tasks"][0]["expected_claims_total"] = 1
        spoofed_rep = qm.score_qualification_trials(
            [
                {
                    **base,
                    "pass1": {
                        "valid_json": True,
                        "change_layers": ["", "   ", {"layer": ""}],
                        "layers_total": 1,
                        "layers_covered": 1,
                        "claim_ledger": [""],
                        "claims_total": 1,
                        "claims_covered": 1,
                    },
                }
            ],
            manifest=spoof_manifest,
        )
        p1_spoofed = spoofed_rep["scorecard"][0]["pass1"]
        self.assertEqual(p1_spoofed["layer_coverage"], 0.0)
        self.assertEqual(p1_spoofed["claim_coverage"], 0.0)
        self.assertEqual(p1_spoofed["status"], qm.STATUS_NOT_QUALIFIED)

        # Task manifest expected layers override smaller self-reported totals.
        manifest_with_expected = copy.deepcopy(manifest_no_exp)
        manifest_with_expected["tasks"][0]["expected_layers"] = ["rollover", "readview", "tests", "docs"]
        manifest_with_expected["tasks"][0]["expected_claims_total"] = 2
        partial_rep = qm.score_qualification_trials(
            [
                {
                    **base,
                    "pass1": {
                        "valid_json": True,
                        "change_layers": [{"layer": "rollover", "summary": "a->b"}, "readview: fence"],
                        "layers_total": 2,
                        "layers_covered": 2,
                        "claim_ledger": ["claim_a"],
                        "claims_total": 2,
                        "claims_covered": 1,
                    },
                }
            ],
            manifest=manifest_with_expected,
        )
        p1_partial = partial_rep["scorecard"][0]["pass1"]
        self.assertAlmostEqual(p1_partial["layer_coverage"], 0.5)
        self.assertAlmostEqual(p1_partial["claim_coverage"], 0.5)
        self.assertEqual(p1_partial["status"], qm.STATUS_NOT_QUALIFIED)

    def test_contradictory_defender_skip_not_credited(self) -> None:
        manifest = self._build_manifest_for_scoring()
        clean_base = {
            "task": manifest["tasks"][1],
            "arm": "arm6_layered_ci_complement",
            "model": "model-p3-skip",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 4.0,
            "total_tokens": 4000,
            "findings": [],
        }

        # Defender ran on 2 drafts and disproved both, yet reported defender_skipped=True.
        contradictory = {
            **clean_base,
            "pass3": {
                "draft_findings": 2,
                "kept_findings": 0,
                "disproved_findings": 2,
                "false_positive_drafts": 2,
                "false_positive_kept": 0,
                "true_positive_drafts": 0,
                "true_positive_kept": 0,
                "defender_skipped": True,
            },
        }
        rep_contra = qm.score_qualification_trials([contradictory], manifest=manifest)
        self.assertEqual(rep_contra["scorecard"][0]["pass3"]["clean_pr_zero_cost_skip_rate"], 0.0)
        self.assertEqual(rep_contra["budget_summary"]["clean_prs_defender_skipped"], 0)
        self.assertFalse(rep_contra["per_task"][0]["defender_skipped"])

        # Contradictory false_positive_drafts > 0 with draft_findings=0 is also rejected.
        contra_fp = {
            **clean_base,
            "pass3": {
                "draft_findings": 0,
                "false_positive_drafts": 2,
                "defender_skipped": True,
            },
        }
        rep_fp = qm.score_qualification_trials([contra_fp], manifest=manifest)
        self.assertEqual(rep_fp["scorecard"][0]["pass3"]["clean_pr_zero_cost_skip_rate"], 0.0)
        self.assertFalse(rep_fp["per_task"][0]["defender_skipped"])

        # Explicit defender_skipped=False with draft_findings=0 is not credited as a skip.
        not_skipped = {
            **clean_base,
            "pass3": {"draft_findings": 0, "defender_skipped": False},
        }
        rep_ns = qm.score_qualification_trials([not_skipped], manifest=manifest)
        self.assertEqual(rep_ns["scorecard"][0]["pass3"]["clean_pr_zero_cost_skip_rate"], 0.0)
        self.assertFalse(rep_ns["per_task"][0]["defender_skipped"])

        # Genuine skip (draft_findings=0, defender_skipped=True) IS credited.
        genuine = {
            **clean_base,
            "pass3": {"draft_findings": 0, "kept_findings": 0, "defender_skipped": True},
        }
        rep_ok = qm.score_qualification_trials([genuine], manifest=manifest)
        self.assertEqual(rep_ok["scorecard"][0]["pass3"]["clean_pr_zero_cost_skip_rate"], 1.0)
        self.assertEqual(rep_ok["budget_summary"]["clean_prs_defender_skipped"], 1)
        self.assertTrue(rep_ok["per_task"][0]["defender_skipped"])

    def test_failed_non_clean_trial_excluded_from_pass2_credit(self) -> None:
        manifest = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        task_462 = next(t for t in manifest["tasks"] if t["task_id"] == "qual_hard__treedb__462")
        matching_findings = [
            {
                "file": "collections/native_domain_rollover.go",
                "line": 22,
                "severity": "High",
                "category": "concurrency",
                "title": "Preserve pendingTextBackfill fence across rollover",
                "explanation": "prepareNativeEngineRollover constructs a replacement collection without copying c.pendingTextBackfill.",
                "evidence_symbols": ["prepareNativeEngineRollover", "pendingTextBackfill"],
            },
            {
                "file": "collections/native_text_search.go",
                "line": 76,
                "severity": "High",
                "category": "concurrency",
                "title": "Fence OpenCollectionReadView before capturing pending roots",
                "explanation": "SearchTextAtReadView supplies an unfenced read view and skips the read == nil fence check on missing text-v2 format records.",
                "evidence_symbols": ["OpenCollectionReadView", "SearchTextAtReadView"],
            },
            {
                "file": "collections/native_text_large_corpus_test.go",
                "line": 120,
                "severity": "Medium",
                "category": "MISSING_TEST_PREDICTED_FAIL",
                "title": "Missing regression test for concurrent SearchText during rollover",
                "explanation": "No regression test covers concurrent SearchText during collection rollover with unflushed primary rows before text-v2 backfill materialization completes (pendingTextBackfill fence).",
                "evidence_symbols": ["SearchText", "pendingTextBackfill"],
            },
        ]
        failed_trial = {
            "task": task_462,
            "arm": "arm6_layered_ci_complement",
            "model": "model-p2-fail",
            "reasoning_effort": "medium",
            "ok": False,
            "error": "backend exited with status 1",
            "wall_seconds": 8.0,
            "total_tokens": 9000,
            "findings": matching_findings,
        }

        rep_failed = qm.score_qualification_trials([failed_trial], manifest=manifest)
        p2_failed = rep_failed["scorecard"][0]["pass2"]
        self.assertEqual(p2_failed["cross_file_recall"], 0.0)
        self.assertEqual(p2_failed["cross_file_hits"], 0)
        self.assertEqual(p2_failed["cross_file_total"], 3)
        self.assertEqual(p2_failed["missing_test_recall"], 0.0)
        self.assertEqual(p2_failed["missing_test_hits"], 0)
        self.assertEqual(p2_failed["missing_test_total"], 1)
        self.assertEqual(p2_failed["overall_defect_recall"], 0.0)
        self.assertEqual(p2_failed["status"], qm.STATUS_NOT_QUALIFIED)
        self.assertIn("failed_trial", p2_failed["match_modes"])
        self.assertEqual(rep_failed["per_task"][0]["matched_count"], 0)
        self.assertEqual(rep_failed["per_task"][0]["match_mode"], "failed_trial")

        # Even explicit matched_golden_indices cannot grant recall credit to a failed trial.
        rep_explicit = qm.score_qualification_trials(
            [{**failed_trial, "matched_golden_indices": [0, 1, 2]}],
            manifest=manifest,
        )
        p2_explicit = rep_explicit["scorecard"][0]["pass2"]
        self.assertEqual(p2_explicit["cross_file_recall"], 0.0)
        self.assertEqual(p2_explicit["missing_test_recall"], 0.0)
        self.assertEqual(p2_explicit["status"], qm.STATUS_NOT_QUALIFIED)
        self.assertEqual(rep_explicit["per_task"][0]["matched_count"], 0)
        self.assertEqual(rep_explicit["per_task"][0]["match_mode"], "failed_trial")

        # Flipping ok=True on the exact same findings against a 1-task manifest credits 100% recall and QUALIFIED.
        single_task_manifest = {**manifest, "count": 1, "tasks": [task_462]}
        rep_ok = qm.score_qualification_trials(
            [{**failed_trial, "ok": True, "error": ""}], manifest=single_task_manifest
        )
        p2_ok = rep_ok["scorecard"][0]["pass2"]
        self.assertEqual(p2_ok["cross_file_recall"], 1.0)
        self.assertEqual(p2_ok["missing_test_recall"], 1.0)
        self.assertEqual(p2_ok["status"], qm.STATUS_QUALIFIED)

        # Scoring the same single-task success against the full 8-task manifest marks it incomplete (4lF)
        # and caps status at BORDERLINE rather than QUALIFIED.
        rep_partial = qm.score_qualification_trials(
            [{**failed_trial, "ok": True, "error": ""}], manifest=manifest
        )
        row_partial = rep_partial["scorecard"][0]
        self.assertFalse(row_partial["complete"])
        self.assertEqual(row_partial["observed_tasks"], 1)
        self.assertEqual(row_partial["expected_tasks"], 8)
        self.assertEqual(len(row_partial["missing_task_ids"]), 7)
        self.assertEqual(row_partial["pass2"]["cross_file_recall"], 1.0)
        self.assertEqual(row_partial["pass2"]["status"], qm.STATUS_BORDERLINE)
        self.assertTrue(any("incomplete checkpoint" in n for n in row_partial["pass2"]["notes"]))
        self.assertIn("incomplete 1/8", qm.render_markdown_report(rep_partial))

    def test_defender_count_validation_rejects_malformed_and_contradictory_telemetry(self) -> None:
        self.assertTrue(qm._is_valid_nonneg_int(0))
        self.assertTrue(qm._is_valid_nonneg_int(3))
        self.assertTrue(qm._is_valid_nonneg_int(2.0))
        for bad in (True, False, -1, -0.5, 1.5, float("nan"), float("inf"), float("-inf"), "1", None, []):
            self.assertFalse(qm._is_valid_nonneg_int(bad), f"expected invalid: {bad!r}")

        manifest = self._build_manifest_for_scoring()
        bug_task = manifest["tasks"][0]
        clean_task = manifest["tasks"][1]
        one_finding = [
            {
                "file": "collections/native_domain_rollover.go",
                "line": 22,
                "severity": "High",
                "category": "concurrency",
                "title": "pendingTextBackfill dropped",
                "explanation": "dropped across rollover",
            }
        ]
        clean_base = {
            "task": clean_task,
            "arm": "arm6_layered_ci_complement",
            "model": "model-p3-val",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 4.0,
            "total_tokens": 4000,
            "findings": [],
        }

        # Exact Codex regression case: clean control with findings=[], draft_findings=0,
        # fp=1/0, tp=1/1 must be rejected and MUST NOT qualify Pass 3.
        spoofed_clean = {
            **clean_base,
            "pass3": {
                "draft_findings": 0,
                "kept_findings": 0,
                "false_positive_drafts": 1,
                "false_positive_kept": 0,
                "true_positive_drafts": 1,
                "true_positive_kept": 1,
                "defender_skipped": True,
            },
        }
        rep_spoof = qm.score_qualification_trials([spoofed_clean], manifest=manifest)
        p3_spoof = rep_spoof["scorecard"][0]["pass3"]
        self.assertIsNone(p3_spoof["fp_suppression_rate"])
        self.assertIsNone(p3_spoof["tp_preservation_rate"])
        self.assertEqual(p3_spoof["clean_pr_zero_cost_skip_rate"], 0.0)
        self.assertNotEqual(p3_spoof["status"], qm.STATUS_QUALIFIED)

        # Clean control cannot fabricate TP preservation even when counts sum properly.
        clean_with_tp = {
            **clean_base,
            "findings": one_finding,
            "pass3": {
                "draft_findings": 1,
                "false_positive_drafts": 0,
                "false_positive_kept": 0,
                "true_positive_drafts": 1,
                "true_positive_kept": 1,
                "defender_skipped": False,
            },
        }
        self.assertEqual(
            qm._extract_valid_defender_counts(clean_with_tp["pass3"], is_clean=True, findings_count=1),
            (None, None),
        )

        # Malformed types, negative counts, kept > drafts, sum > draft_findings, kept != len(findings).
        invalid_cases = [
            # bool / non-int float / negative / NaN / Inf
            ({"draft_findings": True, "false_positive_drafts": 1, "false_positive_kept": 0}, False, 0),
            ({"draft_findings": 1.5, "false_positive_drafts": 1, "false_positive_kept": 0}, False, 0),
            ({"draft_findings": -1, "false_positive_drafts": 0, "false_positive_kept": 0}, False, 0),
            ({"draft_findings": float("nan"), "false_positive_drafts": 1, "false_positive_kept": 0}, False, 0),
            ({"draft_findings": float("inf"), "false_positive_drafts": 1, "false_positive_kept": 0}, False, 0),
            ({"false_positive_drafts": True, "false_positive_kept": False}, False, 0),
            ({"true_positive_drafts": 1.2, "true_positive_kept": 1}, False, 1),
            ({"false_positive_drafts": 1, "false_positive_kept": -1}, False, 0),
            # Partial pair
            ({"false_positive_drafts": 1}, False, 0),
            ({"true_positive_kept": 1}, False, 1),
            # kept > drafts
            ({"false_positive_drafts": 1, "false_positive_kept": 2}, False, 2),
            ({"true_positive_drafts": 1, "true_positive_kept": 2}, False, 2),
            # draft sums exceed draft_findings (both pairs and single pair)
            (
                {
                    "draft_findings": 1,
                    "false_positive_drafts": 1,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 1,
                    "true_positive_kept": 1,
                },
                False,
                1,
            ),
            ({"draft_findings": 1, "false_positive_drafts": 2, "false_positive_kept": 0}, False, 0),
            ({"draft_findings": 1, "true_positive_drafts": 2, "true_positive_kept": 1}, False, 1),
            # fp_kept + tp_kept contradicts len(findings)
            (
                {
                    "draft_findings": 2,
                    "false_positive_drafts": 1,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 1,
                    "true_positive_kept": 1,
                },
                False,
                0,
            ),
            (
                {
                    "draft_findings": 2,
                    "false_positive_drafts": 1,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 1,
                    "true_positive_kept": 1,
                },
                False,
                2,
            ),
        ]
        for p3, is_clean_flag, f_count in invalid_cases:
            self.assertEqual(
                qm._extract_valid_defender_counts(p3, is_clean=is_clean_flag, findings_count=f_count),
                (None, None),
                f"expected rejection for p3={p3!r}, is_clean={is_clean_flag}, findings={f_count}",
            )

        # Valid clean control with suppressed FP draft (and TP 0/0) IS accepted for fp_suppression_rate only.
        valid_clean_fp = {
            **clean_base,
            "pass3": {
                "draft_findings": 1,
                "false_positive_drafts": 1,
                "false_positive_kept": 0,
                "true_positive_drafts": 0,
                "true_positive_kept": 0,
                "defender_skipped": False,
            },
        }
        rep_valid_clean = qm.score_qualification_trials([valid_clean_fp], manifest=manifest)
        p3_vc = rep_valid_clean["scorecard"][0]["pass3"]
        self.assertEqual(p3_vc["fp_suppression_rate"], 1.0)
        self.assertIsNone(p3_vc["tp_preservation_rate"])
        self.assertEqual(p3_vc["status"], qm.STATUS_BORDERLINE)

        # Valid bug trial with consistent counts IS accepted.
        valid_bug = {
            "task": bug_task,
            "arm": "arm6_layered_ci_complement",
            "model": "model-p3-val",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 6.0,
            "total_tokens": 6000,
            "findings": one_finding,
            "pass3": {
                "draft_findings": 2,
                "false_positive_drafts": 1,
                "false_positive_kept": 0,
                "true_positive_drafts": 1,
                "true_positive_kept": 1,
                "defender_skipped": False,
            },
        }
        rep_ok = qm.score_qualification_trials([valid_clean_fp, valid_bug], manifest=manifest)
        p3_ok = rep_ok["scorecard"][0]["pass3"]
        self.assertEqual(p3_ok["fp_suppression_rate"], 1.0)
        self.assertEqual(p3_ok["tp_preservation_rate"], 1.0)
        self.assertEqual(p3_ok["status"], qm.STATUS_QUALIFIED)

    def test_cli_dry_run_on_checked_in_qualify_n8(self) -> None:
        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = qm.main(
                [
                    "--manifest",
                    str(pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json"),
                    "--dry-run",
                ]
            )
        self.assertEqual(rc, 0)
        out = buf.getvalue()
        self.assertIn("DRY RUN", out)
        self.assertIn("qual_hard__treedb__462", out)
        self.assertIn("arm6_layered_ci_complement", out)
        self.assertIn("Budget Ceiling", out)

    def test_coderabbit_review_regressions(self) -> None:
        # 4k9: Self-reported 1/1 without manifest expectations cannot qualify Pass 1.
        manifest_no_exp = json.loads(
            (pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8")
        )
        task_462 = dict(
            next(t for t in manifest_no_exp["tasks"] if t["task_id"] == "qual_hard__treedb__462")
        )
        for key in (
            "expected_layers_total",
            "expected_layer_count",
            "expected_layers",
            "expected_claims_total",
            "expected_claim_count",
            "expected_claims",
        ):
            task_462.pop(key, None)
        self_reported = {
            "task": task_462,
            "arm": "arm6_layered_ci_complement",
            "model": "model-self-11",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 5.0,
            "total_tokens": 5000,
            "findings": [],
            "pass1": {
                "valid_json": True,
                "change_layers": ["rollover"],
                "layers_total": 1,
                "layers_covered": 1,
                "claim_ledger": ["claim"],
                "claims_total": 1,
                "claims_covered": 1,
            },
            # 4lA: model-produced pass2.matched_golden_indices must be ignored by scorer.
            "pass2": {"matched_golden_indices": [0, 1, 2]},
        }
        rep_4k9_4la = qm.score_qualification_trials(
            [self_reported], manifest={**manifest_no_exp, "count": 1, "tasks": [task_462]}
        )
        row = rep_4k9_4la["scorecard"][0]
        self.assertIsNone(row["pass1"]["layer_coverage"])
        self.assertIsNone(row["pass1"]["claim_coverage"])
        self.assertEqual(row["pass1"]["status"], qm.STATUS_BORDERLINE)
        self.assertEqual(row["pass2"]["cross_file_recall"], 0.0)
        self.assertEqual(row["pass2"]["missing_test_recall"], 0.0)
        self.assertNotEqual(row["pass2"]["status"], qm.STATUS_QUALIFIED)

        # 4lC: _is_valid_defender_skip requires explicit True, draft_findings=0, findings=[], zero kept/disproved.
        self.assertTrue(
            qm._is_valid_defender_skip(
                {"defender_skipped": True, "draft_findings": 0, "kept_findings": 0, "disproved_findings": 0},
                findings_count=0,
            )
        )
        for p3_bad, fc in (
            ({"defender_skipped": True, "draft_findings": 0}, 1),
            ({"draft_findings": 0, "kept_findings": 0}, 0),
            ({"defender_skipped": True}, 0),
            ({"defender_skipped": True, "draft_findings": 0, "kept_findings": 1}, 0),
            ({"defender_skipped": True, "draft_findings": 0, "disproved_findings": 1}, 0),
            ({"defender_skipped": True, "draft_findings": 0, "true_positive_kept": 1}, 0),
            ({"defender_skipped": True, "draft_findings": 0, "false_positive_kept": 1}, 0),
        ):
            self.assertFalse(qm._is_valid_defender_skip(p3_bad, findings_count=fc), f"expected reject: {p3_bad} fc={fc}")

        # 4lA & 4lP: run_single_trial strips pass2.matched_golden_indices and survives write_atif_trajectory failure.
        class FakeDaemon:
            def __init__(self, *args, **kwargs):
                self.url = "http://127.0.0.1:0/mcp"

            def start(self, server_profile: str = "") -> None:
                pass

            def assert_review_v2_capabilities(self) -> None:
                pass

            def stop(self) -> None:
                pass

        with tempfile.TemporaryDirectory(prefix="cr_regressions_") as td:
            td_path = Path(td)
            repos_dir = td_path / "repos"
            (repos_dir / task_462["task_id"]).mkdir(parents=True)
            traj_file = td_path / "not_a_dir"
            traj_file.write_text("blocker", encoding="utf-8")
            raw_reply = json.dumps(
                {
                    "summary": "ok",
                    "findings": [],
                    "pass1": {"change_layers": ["rollover"], "claim_ledger": ["c1"]},
                    "pass2": {"matched_golden_indices": [0, 1, 2], "tokens": 1200},
                    "pass3": {"draft_findings": 0, "kept_findings": 0, "defender_skipped": True},
                }
            )
            fake_res = {
                "ok": True,
                "error": "",
                "raw_text": raw_reply,
                "wall_seconds": 1.2,
                "total_tokens": 3400,
                "input_tokens": 3000,
                "output_tokens": 400,
                "token_usage_known": True,
                "cost_usage_known": False,
                "num_turns": 1,
                "cost_usd": 0.0,
                "tool_calls": [],
                "mcp_tool_calls": 0,
                "local_tool_calls": 0,
            }
            with (
                mock.patch.object(rre, "create_cutoff_repo"),
                mock.patch.object(rre, "get_bounded_diff", return_value="diff --git a/x b/x"),
                mock.patch.object(rre, "LocalReviewMCPDaemon", FakeDaemon),
                mock.patch.object(rre, "run_backend_cli", return_value=fake_res),
                mock.patch.object(
                    rre.jg,
                    "verify_citations_at_commit",
                    return_value={"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                ),
                mock.patch("sys.stderr", new=io.StringIO()) as err_buf,
            ):
                tr = rre.run_single_trial(
                    task=task_462,
                    arm="arm6_layered_ci_complement",
                    backend="codex",
                    model="gpt-6.2-medium",
                    repos_dir=repos_dir,
                    treedb_bin="treedb-repo-mcp",
                    traj_dir=traj_file,
                    timeout_s=30,
                )
            self.assertNotIn("matched_golden_indices", tr["pass2"])
            self.assertEqual(tr["total_tokens"], 3400)
            self.assertEqual(tr["atif_path"], "")
            self.assertIn("atif_error", tr)
            self.assertIn("WARNING:", err_buf.getvalue())

        # 4lI: nonzero exit with {"usage":"unavailable"} returns ok=False, usage_unknown=True without crashing.
        class ExitProc:
            returncode = 1
            pid = 9999

            def __init__(self, stdout: str, stderr: str):
                self._stdout = stdout
                self._stderr = stderr

            def communicate(self, timeout=None):
                return (self._stdout, self._stderr)

        for be, bad_stdout in (
            ("agy", json.dumps({"event": "result", "result": {"status": "ERROR", "usage": "unavailable"}})),
            ("claude", json.dumps({"type": "result", "is_error": True, "usage": "unavailable"})),
            ("codex", json.dumps({"type": "turn.completed", "usage": "unavailable"})),
        ):
            with mock.patch.object(rre.subprocess, "Popen", return_value=ExitProc(bad_stdout, "boom")):
                res_bad = rre.run_backend_cli(
                    backend=be, model="m", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
                )
            self.assertFalse(res_bad["ok"], f"backend={be}")
            self.assertTrue(res_bad.get("usage_unknown"), f"backend={be}")

        # 4lN: Codex ok=True missing turn.completed marks usage_unknown=True.
        codex_no_usage = "\n".join(
            [
                json.dumps(
                    {
                        "type": "item.completed",
                        "item": {"type": "agent_message", "text": '{"summary":"ok","findings":[]}'},
                    }
                )
            ]
        )
        parsed_codex = rre._parse_codex_output(codex_no_usage, wall=1.0)
        self.assertTrue(parsed_codex["ok"])
        self.assertTrue(parsed_codex["usage_unknown"])
        self.assertFalse(parsed_codex["token_usage_known"])

        # 4lN: Claude ok=True with positive USD but zero tokens stops under --max-total-tokens > 0.
        claude_usd_only = rre._parse_claude_output(
            json.dumps(
                {
                    "type": "result",
                    "is_error": False,
                    "result": '{"summary":"ok","findings":[]}',
                    "total_cost_usd": 0.42,
                    "usage": {},
                }
            ),
            wall=1.0,
        )
        self.assertTrue(claude_usd_only["ok"])
        self.assertFalse(claude_usd_only["token_usage_known"])
        self.assertTrue(claude_usd_only["cost_usage_known"])

        with tempfile.TemporaryDirectory(prefix="cr_tok_vs_usd_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "out.json"

            def fake_usd_only(**kwargs):
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": "",
                    "reasoning_effort": "",
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": True,
                    "error": "",
                    "summary": "ok",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 1.0,
                    "total_tokens": 0,
                    "input_tokens": 0,
                    "output_tokens": 0,
                    "cost_usd": 0.42,
                    "token_usage_known": False,
                    "cost_usage_known": True,
                    "usage_unknown": False,
                    "num_turns": 1,
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=fake_usd_only), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--backend",
                        "claude",
                        "--model",
                        "claude-sonnet-5-5",
                        "--max-total-tokens",
                        "100000",
                        "--est-tokens-per-trial",
                        "25000",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, rre.BUDGET_STOP_EXIT_CODE)
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertIn("unknown_usage_stop", saved["budget_summary"]["budget_stop_reason"])
            self.assertEqual(saved["budget_summary"]["reserved_tokens"], 25000)

        # 4lJ: Resumed run keeps failed-attempt charges against budget without double-counting.
        with tempfile.TemporaryDirectory(prefix="cr_resume_failed_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "out.json"
            calls: list[str] = []

            def fail_known_usage(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": "",
                    "reasoning_effort": "",
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": False,
                    "error": "rate_limit_after_usage",
                    "usage_unknown": False,
                    "token_usage_known": True,
                    "cost_usage_known": True,
                    "summary": "",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 10.0,
                    "total_tokens": 50000,
                    "input_tokens": 40000,
                    "output_tokens": 10000,
                    "cost_usd": 0.32,
                    "num_turns": 1,
                }

            # Run 1: fails task 0 with known 50,000 tokens, stops with exit 3 at 50,000 cap.
            with mock.patch.object(rre, "run_single_trial", side_effect=fail_known_usage), redirect_stdout(io.StringIO()):
                rc1 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "50000",
                        "--est-tokens-per-trial",
                        "50000",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc1, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(len(calls), 1)

            # Run 2: resume with same 50,000 cap must stop BEFORE relaunching task 0!
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=fail_known_usage), redirect_stdout(io.StringIO()):
                rc2 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "50000",
                        "--est-tokens-per-trial",
                        "50000",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc2, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            saved2 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved2["budget_summary"]["cached_tokens"], 50000)
            self.assertEqual(saved2["budget_summary"]["total_tokens"], 50000)

            # Run 3: resume with higher cap retries task 0, succeeds with 10,000, preserves 50,000 prior charge.
            def succeed(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": "",
                    "reasoning_effort": "",
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": True,
                    "error": "",
                    "summary": "ok",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 2.0,
                    "total_tokens": 10000,
                    "input_tokens": 8000,
                    "output_tokens": 2000,
                    "cost_usd": 0.0,
                    "num_turns": 2,
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=succeed), redirect_stdout(io.StringIO()):
                rc3 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "200000",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc3, 0)
            self.assertEqual(len(calls), 2)
            saved3 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved3["budget_summary"]["cached_tokens"], 50000)
            self.assertEqual(saved3["budget_summary"]["spent_tokens"], 20000)
            self.assertEqual(saved3["budget_summary"]["total_tokens"], 70000)
            self.assertEqual(len(saved3["prior_budget_charges"]), 1)

            # Run 4: resuming again reuses both ok trials and keeps total at 70,000 (no double-counting).
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=succeed), redirect_stdout(io.StringIO()):
                rc4 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "200000",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc4, 0)
            self.assertEqual(calls, [])
            saved4 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved4["budget_summary"]["cached_tokens"], 70000)
            self.assertEqual(saved4["budget_summary"]["total_tokens"], 70000)

        # 4lV: dry-run output and budget stop reason clearly document stop-before-next-trial semantics.
        self.assertIn(
            "stop-before-next-trial thresholds",
            rre._format_dry_run_plan(
                manifest_path="m.json",
                arms=["arm6_layered_ci_complement"],
                tasks=[],
                work_items=[],
                cached_count=0,
                model="gpt-6.2-medium",
                reasoning_effort="medium",
                max_prs=8,
                max_total_tokens=10000,
                max_cost_usd=1.0,
                est_tokens_per_trial=0,
            ),
        )

    def test_prior_budget_charges_included_in_report_without_counting_as_trials(self) -> None:
        with tempfile.TemporaryDirectory(prefix="qual_prior_charges_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            retry_cost = 0.002
            checkpoint_path = td_path / "resumed_checkpoint.json"
            checkpoint = {
                "manifest": str(manifest_path),
                "backend": "codex",
                "model": "gpt-6.2-medium",
                "reasoning_effort": "medium",
                "prior_budget_charges": [
                    {
                        "arm": "arm6_layered_ci_complement",
                        "task_id": manifest["tasks"][0]["task_id"],
                        "ok": False,
                        "budget_charged_tokens": 45000,
                        "budget_charged_cost_usd": 1.08,
                        "usage_unknown": True,
                        "error": "codex timed out after 240s",
                    },
                    # Malformed/zero entries must be ignored.
                    {"budget_charged_tokens": 0, "budget_charged_cost_usd": 0.0},
                    {"budget_charged_tokens": -100, "budget_charged_cost_usd": -0.5},
                    {"budget_charged_tokens": True, "budget_charged_cost_usd": False},
                    "not-a-dict",
                ],
                "arms": {
                    "arm6_layered_ci_complement": [
                        {
                            "task": manifest["tasks"][0],
                            "arm": "arm6_layered_ci_complement",
                            "backend": "codex",
                            "model": "gpt-6.2-medium",
                            "reasoning_effort": "medium",
                            "ok": True,
                            "wall_seconds": 2.0,
                            "total_tokens": 100,
                            "input_tokens": 80,
                            "output_tokens": 20,
                            "cost_usd": retry_cost,
                            "findings": [],
                        }
                    ]
                },
            }
            checkpoint_path.write_text(json.dumps(checkpoint), encoding="utf-8")

            out_json = td_path / "scorecard.json"
            out_md = td_path / "scorecard.md"
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc = qm.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--input",
                        str(checkpoint_path),
                        "--format",
                        "json",
                        "--out-json",
                        str(out_json),
                        "--out-md",
                        str(out_md),
                    ]
                )
            self.assertEqual(rc, 0)
            report = json.loads(out_json.read_text(encoding="utf-8"))
            self.assertEqual(len(report["scorecard"]), 1)
            self.assertEqual(report["scorecard"][0]["trials"], 1)
            b = report["budget_summary"]
            self.assertEqual(b["total_trials"], 1)
            self.assertEqual(b["prior_budget_charges_count"], 1)
            self.assertEqual(b["prior_budget_charged_tokens"], 45000)
            self.assertAlmostEqual(b["prior_budget_charged_cost_usd"], 1.08, places=4)
            self.assertEqual(b["total_tokens"], 45100)
            self.assertAlmostEqual(b["estimated_cost_usd"], round(1.08 + retry_cost, 4), places=4)
            md = out_md.read_text(encoding="utf-8")
            self.assertIn("Total trials: **1**", md)
            self.assertIn("45,100", md)
            self.assertIn("Prior-attempt budget charges", md)
            self.assertIn("$1.0820", md)

    def test_pr621_coderabbit_round2_regressions(self) -> None:
        # 1. prepare_corpus validates declared golden_comments_count against computed total.
        with tempfile.TemporaryDirectory(prefix="pr621_cr1_") as td:
            mdir = Path(td) / "manifests"
            shutil.copytree(pc.DEFAULT_MANIFESTS_DIR, mdir)
            qpath = mdir / "qualify_n8.json"
            orig = json.loads(qpath.read_text(encoding="utf-8"))
            # Drop one golden from a task that still has other goldens without updating golden_comments_count.
            mutated = json.loads(json.dumps(orig))
            for task in mutated["tasks"]:
                if len(task.get("golden_comments") or []) >= 2:
                    task["golden_comments"].pop()
                    break
            qpath.write_text(json.dumps(mutated), encoding="utf-8")
            with self.assertRaises(pc.CorpusError) as ctx:
                pc.validate_manifests(mdir)
            self.assertIn("golden_comments_count", str(ctx.exception))

        # 2. qualify_models requires trial repo/base_sha/head_sha to match manifest before crediting.
        with tempfile.TemporaryDirectory(prefix="pr621_cr2_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            t0, t1 = manifest["tasks"]
            t0_updated = {**t0, "head_sha": "f" * 40}
            updated_manifest = {**manifest, "tasks": [t0_updated, t1]}
            old_t0_trial = {
                "attempt_id": "mm-1",
                "task": t0,
                "arm": "arm6_layered_ci_complement",
                "model": "m-rev",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 3.0,
                "total_tokens": 12000,
                "input_tokens": 9600,
                "output_tokens": 2400,
                "cost_usd": 0.12,
                "findings": [],
                "pass1": {
                    "valid_json": True,
                    "change_layers": ["L1", "L2"],
                    "layers_covered": 2,
                    "claim_ledger": ["C1"],
                    "claims_covered": 1,
                },
            }
            matching_t1_trial = {
                **old_t0_trial,
                "attempt_id": "mm-2",
                "task": t1,
                "total_tokens": 8000,
                "input_tokens": 6400,
                "output_tokens": 1600,
                "cost_usd": 0.08,
                "pass3": {
                    "draft_findings": 0,
                    "kept_findings": 0,
                    "disproved_findings": 0,
                    "defender_skipped": True,
                },
            }
            rep = qm.score_qualification_trials([old_t0_trial, matching_t1_trial], manifest=updated_manifest)
            row = rep["scorecard"][0]
            self.assertFalse(row["complete"])
            self.assertEqual(row["missing_task_ids"], [t0["task_id"]])
            self.assertEqual(row["observed_tasks"], 1)
            self.assertEqual(len(row["revision_mismatches"]), 1)
            self.assertEqual(row["revision_mismatches"][0]["task_id"], t0["task_id"])
            self.assertEqual(row["total_tokens"], 20000)
            self.assertAlmostEqual(row["estimated_cost_usd"], 0.20, places=4)
            self.assertEqual(rep["budget_summary"]["total_tokens"], 20000)
            self.assertEqual(rep["budget_summary"]["revision_mismatches_count"], 1)
            self.assertEqual(row["pass1"]["status"], qm.STATUS_BORDERLINE)
            md = qm.render_markdown_report(rep)
            self.assertIn("Revision-Mismatched Evidence", md)

        # 3. Pass 3 requires successful results for all planned clean controls before allowing QUALIFIED.
        clean_tasks = [
            {
                "task_id": f"clean_{i}",
                "repo": "example/synth",
                "base_sha": f"{i + 1:040x}",
                "head_sha": f"{i + 11:040x}",
                "is_clean": True,
                "qual_bucket": "clean_control",
                "changed_lines": 40,
                "expected_layers_total": 1,
                "expected_claims_total": 1,
                "golden_comments": [],
            }
            for i in range(3)
        ]
        bug_task = {
            "task_id": "bug_0",
            "repo": "example/synth",
            "base_sha": "a" * 40,
            "head_sha": "b" * 40,
            "is_clean": False,
            "qual_bucket": "hard_multifile",
            "expected_layers_total": 1,
            "expected_claims_total": 1,
            "golden_comments": [],
        }
        p3_manifest = {"manifest_name": "p3_clean_check", "tasks": [bug_task, *clean_tasks]}
        p3_trials = [
            {
                "attempt_id": "p3-bug",
                "task": bug_task,
                "arm": "arm6_layered_ci_complement",
                "model": "m-p3",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 2.0,
                "total_tokens": 5000,
                "findings": [{"file": f"f{i}.go", "line": i + 1, "severity": "High", "category": "bug", "title": f"bug {i}"} for i in range(5)],
                "pass3": {
                    "draft_findings": 10,
                    "kept_findings": 5,
                    "disproved_findings": 5,
                    "false_positive_drafts": 5,
                    "false_positive_kept": 0,
                    "true_positive_drafts": 5,
                    "true_positive_kept": 5,
                    "defender_skipped": False,
                },
            },
            {
                "attempt_id": "p3-c0",
                "task": clean_tasks[0],
                "arm": "arm6_layered_ci_complement",
                "model": "m-p3",
                "reasoning_effort": "medium",
                "ok": True,
                "wall_seconds": 2.0,
                "total_tokens": 2000,
                "findings": [],
                "pass3": {"draft_findings": 0, "kept_findings": 0, "disproved_findings": 0, "defender_skipped": True},
            },
            {
                "attempt_id": "p3-c1",
                "task": clean_tasks[1],
                "arm": "arm6_layered_ci_complement",
                "model": "m-p3",
                "reasoning_effort": "medium",
                "ok": False,
                "error": "timeout",
                "wall_seconds": 240.0,
                "total_tokens": 0,
                "findings": [],
            },
            {
                "attempt_id": "p3-c2",
                "task": clean_tasks[2],
                "arm": "arm6_layered_ci_complement",
                "model": "m-p3",
                "reasoning_effort": "medium",
                "ok": False,
                "error": "timeout",
                "wall_seconds": 240.0,
                "total_tokens": 0,
                "findings": [],
            },
        ]
        p3_rep = qm.score_qualification_trials(p3_trials, manifest=p3_manifest)
        p3_row = p3_rep["scorecard"][0]
        self.assertTrue(p3_row["complete"])
        self.assertEqual(p3_row["pass3"]["clean_pr_total"], 1)
        self.assertEqual(p3_row["pass3"]["clean_pr_fp_count"], 0)
        self.assertEqual(p3_row["pass3"]["clean_pr_failed_count"], 2)
        self.assertAlmostEqual(p3_row["pass3"]["clean_pr_fp_rate"], 0.0)
        self.assertEqual(p3_row["pass3"]["status"], qm.STATUS_BORDERLINE)
        self.assertTrue(any("clean-control" in n for n in p3_row["pass3"]["notes"]))
        # When all 3 clean controls succeed with 0 findings, Pass 3 reaches QUALIFIED.
        p3_trials_all_ok = [
            {**tr, "ok": True, "error": "", "pass3": {"draft_findings": 0, "kept_findings": 0, "disproved_findings": 0, "defender_skipped": True}}
            if tr["task"]["is_clean"]
            else tr
            for tr in p3_trials
        ]
        p3_rep_ok = qm.score_qualification_trials(p3_trials_all_ok, manifest=p3_manifest)
        self.assertEqual(p3_rep_ok["scorecard"][0]["pass3"]["status"], qm.STATUS_QUALIFIED)

        # 4. Prevent double-counting across resumed checkpoint snapshots (with IDs and legacy without IDs).
        with tempfile.TemporaryDirectory(prefix="pr621_cr4_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            t0, t1 = manifest["tasks"]
            snap1 = {
                "run_id": "run-1",
                "model": "gpt-6.2-medium",
                "reasoning_effort": "medium",
                "arms": {
                    "arm6_layered_ci_complement": [
                        {
                            "attempt_id": "att-fail-1",
                            "run_id": "run-1",
                            "task": t0,
                            "arm": "arm6_layered_ci_complement",
                            "model": "gpt-6.2-medium",
                            "reasoning_effort": "medium",
                            "ok": False,
                            "error": "timeout",
                            "total_tokens": 0,
                            "budget_charged_tokens": 45000,
                            "budget_charged_cost_usd": 1.0,
                            "findings": [],
                        }
                    ]
                },
            }
            snap2 = {
                "run_id": "run-2",
                "resumed_from_run_id": "run-1",
                "model": "gpt-6.2-medium",
                "reasoning_effort": "medium",
                "prior_budget_charges": [
                    {
                        "attempt_id": "att-fail-1",
                        "run_id": "run-1",
                        "arm": "arm6_layered_ci_complement",
                        "task_id": t0["task_id"],
                        "ok": False,
                        "budget_charged_tokens": 45000,
                        "budget_charged_cost_usd": 1.0,
                        "superseded": True,
                        "error": "timeout",
                    }
                ],
                "arms": {
                    "arm6_layered_ci_complement": [
                        {
                            "attempt_id": "att-ok-1",
                            "run_id": "run-2",
                            "task": t0,
                            "arm": "arm6_layered_ci_complement",
                            "model": "gpt-6.2-medium",
                            "reasoning_effort": "medium",
                            "ok": True,
                            "total_tokens": 10000,
                            "cost_usd": 0.1,
                            "findings": [],
                        }
                    ]
                },
            }
            distinct_run = {
                "run_id": "run-3",
                "model": "gpt-6.2-medium",
                "reasoning_effort": "medium",
                "arms": {
                    "arm6_layered_ci_complement": [
                        {
                            "attempt_id": "att-ok-2",
                            "run_id": "run-3",
                            "task": t1,
                            "arm": "arm6_layered_ci_complement",
                            "model": "gpt-6.2-medium",
                            "reasoning_effort": "medium",
                            "ok": True,
                            "total_tokens": 5000,
                            "cost_usd": 0.05,
                            "findings": [],
                        }
                    ]
                },
            }
            s1_path = td_path / "s1.json"
            s2_path = td_path / "s2.json"
            s3_path = td_path / "s3.json"
            s1_path.write_text(json.dumps(snap1), encoding="utf-8")
            s2_path.write_text(json.dumps(snap2), encoding="utf-8")
            s3_path.write_text(json.dumps(distinct_run), encoding="utf-8")
            out_json = td_path / "reconciled.json"
            with redirect_stdout(io.StringIO()):
                rc = qm.main(
                    ["--manifest", str(manifest_path), "--input", str(s1_path), str(s2_path), str(s3_path), "--out-json", str(out_json)]
                )
            self.assertEqual(rc, 0)
            rec_rep = json.loads(out_json.read_text(encoding="utf-8"))
            self.assertEqual(rec_rep["budget_summary"]["total_trials"], 2)
            self.assertEqual(rec_rep["budget_summary"]["prior_budget_charges_count"], 1)
            self.assertEqual(rec_rep["budget_summary"]["total_tokens"], 60000)
            self.assertAlmostEqual(rec_rep["budget_summary"]["estimated_cost_usd"], 1.15, places=4)

            # Legacy overlapping snapshots without attempt_id must be rejected.
            legacy1 = {
                "model": "gpt-6.2-medium",
                "arms": {
                    "arm6_layered_ci_complement": [
                        {
                            "task": t0,
                            "arm": "arm6_layered_ci_complement",
                            "model": "gpt-6.2-medium",
                            "ok": False,
                            "error": "timeout",
                            "budget_charged_tokens": 45000,
                            "budget_charged_cost_usd": 1.0,
                            "findings": [],
                        }
                    ]
                },
            }
            legacy2 = {
                "model": "gpt-6.2-medium",
                "prior_budget_charges": [
                    {
                        "arm": "arm6_layered_ci_complement",
                        "task_id": t0["task_id"],
                        "ok": False,
                        "error": "timeout",
                        "budget_charged_tokens": 45000,
                        "budget_charged_cost_usd": 1.0,
                    }
                ],
                "arms": {"arm6_layered_ci_complement": []},
            }
            l1_path = td_path / "l1.json"
            l2_path = td_path / "l2.json"
            l1_path.write_text(json.dumps(legacy1), encoding="utf-8")
            l2_path.write_text(json.dumps(legacy2), encoding="utf-8")
            err_buf = io.StringIO()
            with redirect_stderr(err_buf):
                rc_legacy = qm.main(["--manifest", str(manifest_path), "--input", str(l1_path), str(l2_path)])
            self.assertEqual(rc_legacy, 1)
            self.assertIn("overlapping checkpoint", err_buf.getvalue())

        # 5. README documents required positive-integer expected_layers_total / expected_claims_total.
        readme_text = (Path(__file__).resolve().parent / "README.md").read_text(encoding="utf-8")
        self.assertIn("expected_layers_total", readme_text)
        self.assertIn("expected_claims_total", readme_text)
        self.assertIn("independently of model output", readme_text)

        # 6. Partial token breakdown conservatively prices unaccounted remainder tokens.
        in_rate, out_rate, _ = rre.lookup_model_pricing("gemini-4-carbon")
        partial_in_cost = rre.estimate_trial_cost_usd("gemini-4-carbon", 1_000, 0, total_tokens=100_000)
        partial_out_cost = rre.estimate_trial_cost_usd("gemini-4-carbon", 0, 1_000, total_tokens=100_000)
        expected_partial_in = round((1_000 * in_rate + 99_000 * max(in_rate, out_rate)) / 1_000_000.0, 6)
        expected_partial_out = round((1_000 * out_rate + 99_000 * max(in_rate, out_rate)) / 1_000_000.0, 6)
        self.assertAlmostEqual(partial_in_cost, expected_partial_in, places=6)
        self.assertAlmostEqual(partial_out_cost, expected_partial_out, places=6)
        self.assertAlmostEqual(
            rre.estimate_trial_cost_usd("gemini-4-carbon", 1_000, 0, reported_cost_usd=0.42, total_tokens=100_000),
            0.42,
            places=6,
        )
        self.assertAlmostEqual(
            rre.estimate_trial_cost_usd("gemini-4-carbon", 80_000, 20_000, total_tokens=100_000),
            round((80_000 * in_rate + 20_000 * out_rate) / 1_000_000.0, 6),
            places=6,
        )

        # 7. Non-finite and negative --max-cost-usd values rejected before running trials.
        with tempfile.TemporaryDirectory(prefix="pr621_cr7_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "out.json"
            for bad_val in ("nan", "inf", "-inf", "-0.01"):
                with self.assertRaises(SystemExit):
                    rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--max-cost-usd",
                            bad_val,
                            "--dry-run",
                            "--out",
                            str(out_path),
                        ]
                    )
            with redirect_stdout(io.StringIO()):
                self.assertEqual(
                    rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--max-cost-usd",
                            "0",
                            "--dry-run",
                            "--out",
                            str(out_path),
                        ]
                    ),
                    0,
                )

        # 8. Resuming a USD-only Claude result under an active token quota reserves tokens, preserves USD, and stops.
        with tempfile.TemporaryDirectory(prefix="pr621_cr8_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            fake_bin = td_path / "treedb-repo-mcp"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fp = rre.treedb_bin_fingerprint(str(fake_bin))
            out_path = td_path / "claude_cost_only.json"
            reused_claude = {
                "attempt_id": "claude-ok-1",
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "backend": "claude",
                "model": "claude-sonnet",
                "runner_bin": "",
                "reasoning_effort": "",
                "prompt_fp": rre.prompt_template_fingerprint("arm6_layered_ci_complement"),
                "treedb_bin_fp": fp,
                "ok": True,
                "error": "",
                "findings": [],
                "wall_seconds": 5.0,
                "total_tokens": 0,
                "input_tokens": 0,
                "output_tokens": 0,
                "cost_usd": 0.25,
                "token_usage_known": False,
                "cost_usage_known": True,
                "usage_unknown": False,
            }
            out_path.write_text(
                json.dumps(
                    {
                        "run_id": "r-cost-only",
                        "manifest": str(manifest_path),
                        "backend": "claude",
                        "model": "claude-sonnet",
                        "arms": {"arm6_layered_ci_complement": [reused_claude]},
                    }
                ),
                encoding="utf-8",
            )
            calls: list[str] = []
            with mock.patch.object(rre, "run_single_trial", side_effect=lambda **kw: calls.append(kw["task"]["task_id"]) or reused_claude), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--treedb-bin",
                        str(fake_bin),
                        "--backend",
                        "claude",
                        "--model",
                        "claude-sonnet",
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--max-total-tokens",
                        "200000",
                        "--est-tokens-per-trial",
                        "50000",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved["budget_summary"]["cached_tokens"], 50000)
            self.assertAlmostEqual(saved["budget_summary"]["cached_cost_usd"], 0.25, places=6)
            self.assertIn("unknown_usage_stop", saved["budget_summary"]["budget_stop_reason"])

            # Same check when cost-only record is in prior_budget_charges without usage_unknown.
            out_prior = td_path / "claude_prior_cost_only.json"
            out_prior.write_text(
                json.dumps(
                    {
                        "run_id": "r-prior-cost-only",
                        "manifest": str(manifest_path),
                        "backend": "claude",
                        "model": "claude-sonnet",
                        "prior_budget_charges": [
                            {
                                "attempt_id": "claude-prior-1",
                                "arm": "arm6_layered_ci_complement",
                                "task_id": manifest["tasks"][0]["task_id"],
                                "ok": False,
                                "budget_charged_tokens": 0,
                                "budget_charged_cost_usd": 0.30,
                                "usage_unknown": False,
                            }
                        ],
                        "arms": {"arm6_layered_ci_complement": []},
                    }
                ),
                encoding="utf-8",
            )
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=lambda **kw: calls.append(kw["task"]["task_id"]) or reused_claude), redirect_stdout(io.StringIO()):
                rc_p = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--treedb-bin",
                        str(fake_bin),
                        "--backend",
                        "claude",
                        "--model",
                        "claude-sonnet",
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--max-total-tokens",
                        "200000",
                        "--est-tokens-per-trial",
                        "50000",
                        "--resume",
                        "--out",
                        str(out_prior),
                    ]
                )
            self.assertEqual(rc_p, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            saved_p = json.loads(out_prior.read_text(encoding="utf-8"))
            self.assertEqual(saved_p["budget_summary"]["cached_tokens"], 50000)
            self.assertAlmostEqual(saved_p["budget_summary"]["cached_cost_usd"], 0.30, places=6)

        # 9. Prompt fingerprint invalidates cached trials when playbook/schema changes while keeping prior charge.
        fp_before = rre.prompt_template_fingerprint("arm6_layered_ci_complement")
        with mock.patch.object(rre, "SKILL_REVIEW_LAYERED_CI_COMPLEMENT", rre.SKILL_REVIEW_LAYERED_CI_COMPLEMENT + "\n# changed"):
            fp_playbook_changed = rre.prompt_template_fingerprint("arm6_layered_ci_complement")
        with mock.patch.object(rre, "LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS", rre.LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS + "\n"):
            fp_schema_changed = rre.prompt_template_fingerprint("arm6_layered_ci_complement")
        self.assertNotEqual(fp_before, fp_playbook_changed)
        self.assertNotEqual(fp_before, fp_schema_changed)

        with tempfile.TemporaryDirectory(prefix="pr621_cr9_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=1)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            fake_bin = td_path / "treedb-repo-mcp"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            bin_fp = rre.treedb_bin_fingerprint(str(fake_bin))
            out_path = td_path / "prompt_fp.json"
            stale_trial = {
                "attempt_id": "stale-prompt-1",
                "task": manifest["tasks"][0],
                "arm": "arm6_layered_ci_complement",
                "backend": "codex",
                "model": "gpt-6.2-medium",
                "runner_bin": "",
                "reasoning_effort": "medium",
                "prompt_fp": "deadbeef00000000",
                "treedb_bin_fp": bin_fp,
                "ok": True,
                "wall_seconds": 1.0,
                "findings": [],
                "total_tokens": 9000,
                "input_tokens": 7000,
                "output_tokens": 2000,
                "cost_usd": 0.06,
            }
            out_path.write_text(
                json.dumps(
                    {
                        "run_id": "r-stale-prompt",
                        "manifest": str(manifest_path),
                        "backend": "codex",
                        "model": "gpt-6.2-medium",
                        "reasoning_effort": "medium",
                        "arms": {"arm6_layered_ci_complement": [stale_trial]},
                    }
                ),
                encoding="utf-8",
            )
            calls = []

            def fresh_trial(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    **stale_trial,
                    "attempt_id": "fresh-prompt-2",
                    "prompt_fp": rre.prompt_template_fingerprint(kwargs["arm"]),
                    "total_tokens": 10000,
                    "cost_usd": 0.07,
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=fresh_trial), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--treedb-bin",
                        str(fake_bin),
                        "--backend",
                        "codex",
                        "--model",
                        "gpt-6.2-medium",
                        "--reasoning-effort",
                        "medium",
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 0)
            self.assertEqual(calls, [manifest["tasks"][0]["task_id"]])
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(len(saved["prior_budget_charges"]), 1)
            self.assertEqual(saved["prior_budget_charges"][0]["attempt_id"], "stale-prompt-1")
            self.assertEqual(saved["prior_budget_charges"][0]["budget_charged_tokens"], 9000)
            self.assertAlmostEqual(saved["prior_budget_charges"][0]["budget_charged_cost_usd"], 0.06, places=6)
            self.assertEqual(saved["budget_summary"]["total_tokens"], 19000)

    def test_issue_630_followup_regressions(self) -> None:
        # 1. PRRT_kwDOV7_xSs7Gjdwz / PRRT_kwDOV7_xSs7Gjhga: exclude out-of-manifest tasks
        #    from qualification metrics while retaining charges; keep raw-task fallback when manifest=None.
        here = Path(__file__).resolve().parent
        qual_manifest = json.loads((here / "manifests" / "qualify_n8.json").read_text(encoding="utf-8"))
        sentry_manifest = json.loads((here / "manifests" / "martian_n20_pilot.json").read_text(encoding="utf-8"))
        sentry_task = next(t for t in sentry_manifest["tasks"] if t["task_id"] == "martian__sentry__sentry__93824")

        in_manifest_trials = []
        for idx, t in enumerate(qual_manifest["tasks"]):
            findings = []
            matched = []
            for gi, gc in enumerate(t.get("golden_comments") or []):
                if t["task_id"] == "qual_hard__treedb__462" and qm._is_missing_test_golden(gc):
                    continue
                matched.append(gi)
            in_manifest_trials.append(
                {
                    "attempt_id": f"oom-in-{idx}",
                    "task": t,
                    "arm": "arm6_layered_ci_complement",
                    "model": "m-oom",
                    "reasoning_effort": "medium",
                    "ok": True,
                    "wall_seconds": 2.0,
                    "total_tokens": 5000,
                    "input_tokens": 4000,
                    "output_tokens": 1000,
                    "cost_usd": 0.05,
                    "findings": findings,
                    "matched_golden_indices": matched,
                    "pass1": {
                        "valid_json": True,
                        "change_layers": [f"L{i}" for i in range(t.get("expected_layers_total", 1))],
                        "claim_ledger": [f"C{i}" for i in range(t.get("expected_claims_total", 1))],
                    },
                }
            )
        base_rep = qm.score_qualification_trials(in_manifest_trials, manifest=qual_manifest)
        base_row = base_rep["scorecard"][0]
        self.assertEqual(base_row["pass2"]["status"], qm.STATUS_BORDERLINE)
        base_mtest_hits = base_row["pass2"]["missing_test_hits"]
        base_mtest_total = base_row["pass2"]["missing_test_total"]

        # Add out-of-manifest bug trial matching its golden comments + out-of-manifest clean FP trial.
        oom_bug_trial = {
            "attempt_id": "oom-sentry-93824",
            "task": sentry_task,
            "arm": "arm6_layered_ci_complement",
            "model": "m-oom",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 2.0,
            "total_tokens": 9000,
            "input_tokens": 7000,
            "output_tokens": 2000,
            "cost_usd": 0.09,
            "findings": [],
            "matched_golden_indices": list(range(len(sentry_task.get("golden_comments") or []))),
        }
        oom_clean_trial = {
            "attempt_id": "oom-clean-fp",
            "task": {
                "task_id": "other_repo__clean__999",
                "repo": "other/repo",
                "is_clean": True,
                "golden_comments": [],
            },
            "arm": "arm6_layered_ci_complement",
            "model": "m-oom",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 1.0,
            "total_tokens": 3000,
            "input_tokens": 2400,
            "output_tokens": 600,
            "cost_usd": 0.03,
            "findings": [{"file": "a.go", "line": 1, "severity": "High", "category": "bug", "title": "FP", "explanation": "fp"}],
        }
        with_oom = qm.score_qualification_trials(
            in_manifest_trials + [oom_bug_trial, oom_clean_trial],
            manifest=qual_manifest,
        )
        oom_row = with_oom["scorecard"][0]
        self.assertTrue(oom_row["complete"])
        self.assertEqual(oom_row["observed_tasks"], len(qual_manifest["tasks"]))
        self.assertEqual(oom_row["pass2"]["status"], qm.STATUS_BORDERLINE)
        self.assertEqual(oom_row["pass2"]["missing_test_hits"], base_mtest_hits)
        self.assertEqual(oom_row["pass2"]["missing_test_total"], base_mtest_total)
        self.assertEqual(oom_row["pass3"]["clean_pr_fp_count"], 0)
        self.assertEqual(len(oom_row["out_of_manifest"]), 2)
        self.assertEqual(with_oom["budget_summary"]["out_of_manifest_count"], 2)
        self.assertEqual(
            with_oom["budget_summary"]["total_tokens"],
            base_rep["budget_summary"]["total_tokens"] + 12000,
        )
        self.assertAlmostEqual(
            with_oom["budget_summary"]["estimated_cost_usd"],
            base_rep["budget_summary"]["estimated_cost_usd"] + 0.12,
            places=4,
        )
        self.assertIn("Out-of-Manifest Evidence", qm.render_markdown_report(with_oom))

        # Raw-task fallback preserved when manifest is omitted.
        no_manifest_rep = qm.score_qualification_trials([oom_clean_trial], manifest=None)
        self.assertEqual(no_manifest_rep["scorecard"][0]["pass3"]["clean_pr_fp_count"], 1)
        self.assertEqual(no_manifest_rep["budget_summary"]["out_of_manifest_count"], 0)

        # 2. PRRT_kwDOV7_xSs7GjhgV: missing-test finding must NOT match production-defect golden.
        rollover_task = next(t for t in qual_manifest["tasks"] if t["task_id"] == "qual_hard__treedb__462")
        goldens = list(rollover_task["golden_comments"])
        prod_indices = {i for i, g in enumerate(goldens) if not qm._is_missing_test_golden(g)}
        test_indices = {i for i, g in enumerate(goldens) if qm._is_missing_test_golden(g)}
        self.assertTrue(prod_indices)
        self.assertTrue(test_indices)
        test_only_finding = {
            "file": "collections/native_domain_rollover.go",
            "line": 120,
            "category": "MISSING_TEST_PREDICTED_FAIL",
            "title": "Missing regression test for prepareNativeEngineRollover pendingTextBackfill rollover fence",
            "explanation": (
                "Add a regression test covering prepareNativeEngineRollover keeping "
                "pendingTextBackfill fence across rollover before draining."
            ),
            "evidence_symbols": ["prepareNativeEngineRollover", "pendingTextBackfill"],
        }
        matched_idx, _ = qm._match_goldens_for_trial(goldens, [test_only_finding])
        self.assertFalse(matched_idx & prod_indices)
        self.assertTrue(matched_idx & test_indices)

        # 3. PRRT_kwDOV7_xSs7GjhgY: preserve successful trial evidence when a later checkpoint
        #    carries only its charge in prior_budget_charges (charge counted once; failures still suppressed).
        task0 = qual_manifest["tasks"][0]
        cp_a = {
            "run_id": "run-a",
            "model": "cand-a",
            "reasoning_effort": "medium",
            "arms": {
                "arm6_layered_ci_complement": [
                    {
                        "attempt_id": "ok-a-1",
                        "run_id": "run-a",
                        "task": task0,
                        "ok": True,
                        "wall_seconds": 3.0,
                        "total_tokens": 10000,
                        "input_tokens": 8000,
                        "output_tokens": 2000,
                        "cost_usd": 0.10,
                        "findings": [],
                    },
                    {
                        "attempt_id": "fail-a-1",
                        "run_id": "run-a",
                        "task": task0,
                        "ok": False,
                        "error": "boom",
                        "wall_seconds": 1.0,
                        "total_tokens": 4000,
                        "input_tokens": 3200,
                        "output_tokens": 800,
                        "cost_usd": 0.04,
                        "findings": [],
                    },
                ]
            },
        }
        cp_b = {
            "run_id": "run-b",
            "resumed_from_run_id": "run-a",
            "model": "cand-b",
            "reasoning_effort": "medium",
            "prior_budget_charges": [
                {
                    "attempt_id": "ok-a-1",
                    "run_id": "run-a",
                    "arm": "arm6_layered_ci_complement",
                    "task_id": task0["task_id"],
                    "ok": True,
                    "budget_charged_tokens": 12000,
                    "budget_charged_cost_usd": 0.12,
                },
                {
                    "attempt_id": "fail-a-1",
                    "run_id": "run-a",
                    "arm": "arm6_layered_ci_complement",
                    "task_id": task0["task_id"],
                    "ok": False,
                    "budget_charged_tokens": 4000,
                    "budget_charged_cost_usd": 0.04,
                },
            ],
            "arms": {
                "arm6_layered_ci_complement": [
                    {
                        "attempt_id": "ok-b-1",
                        "run_id": "run-b",
                        "task": task0,
                        "ok": True,
                        "wall_seconds": 2.0,
                        "total_tokens": 8000,
                        "input_tokens": 6400,
                        "output_tokens": 1600,
                        "cost_usd": 0.08,
                        "findings": [],
                    }
                ]
            },
        }
        rec_trials, rec_priors = qm.reconcile_checkpoint_payloads([cp_a, cp_b])
        rec_ids = [t["attempt_id"] for t in rec_trials]
        self.assertIn("ok-a-1", rec_ids)
        self.assertIn("ok-b-1", rec_ids)
        self.assertNotIn("fail-a-1", rec_ids)
        self.assertEqual([p["attempt_id"] for p in rec_priors], ["fail-a-1"])
        rec_rep = qm.score_qualification_trials(rec_trials, manifest=qual_manifest, prior_budget_charges=rec_priors)
        models_seen = {r["model"] for r in rec_rep["scorecard"]}
        self.assertEqual(models_seen, {"cand-a", "cand-b"})
        # Total tokens: ok-a-1 max(10000, 12000) + ok-b-1 8000 + fail-a-1 prior 4000 = 24000 (counted once).
        self.assertEqual(rec_rep["budget_summary"]["total_tokens"], 24000)
        self.assertAlmostEqual(rec_rep["budget_summary"]["estimated_cost_usd"], 0.24, places=4)
        self.assertEqual(rec_rep["budget_summary"]["prior_budget_charges_count"], 1)

        # Also verify direct call to score_qualification_trials without reconcile_checkpoint_payloads.
        direct_rep = qm.score_qualification_trials(
            [{**t, "model": "cand-a"} for t in cp_a["arms"]["arm6_layered_ci_complement"]]
            + [{**t, "model": "cand-b"} for t in cp_b["arms"]["arm6_layered_ci_complement"]],
            manifest=qual_manifest,
            prior_budget_charges=cp_b["prior_budget_charges"],
        )
        self.assertEqual({r["model"] for r in direct_rep["scorecard"]}, {"cand-a", "cand-b"})
        self.assertEqual(direct_rep["budget_summary"]["total_tokens"], 24000)

        # 4. PRRT_kwDOV7_xSs7Gjhgb: do not attribute whole-trial tokens to pass2 when pass2.tokens is 0.
        p2_zero_trial = {
            "attempt_id": "p2-zero-1",
            "task": task0,
            "arm": "arm6_layered_ci_complement",
            "model": "m-tok",
            "reasoning_effort": "medium",
            "ok": True,
            "wall_seconds": 3.0,
            "total_tokens": 45000,
            "input_tokens": 36000,
            "output_tokens": 9000,
            "cost_usd": 0.45,
            "findings": [],
            "pass1": {
                "valid_json": True,
                "change_layers": [f"L{i}" for i in range(task0.get("expected_layers_total", 1))],
                "claim_ledger": [f"C{i}" for i in range(task0.get("expected_claims_total", 1))],
            },
            "pass2": {"failure_modes_checked": ["liveness"], "tokens": 0},
        }
        p2_zero_rep = qm.score_qualification_trials([p2_zero_trial], manifest=qual_manifest)
        p2_zero_row = p2_zero_rep["scorecard"][0]
        self.assertIsNone(p2_zero_row["pass2"]["pass2_tokens"])
        self.assertEqual(p2_zero_row["pass2"]["pass2_tokens_measured_trials"], 0)
        self.assertEqual(p2_zero_row["pass1"]["tokens_basis"], "whole_trial_proxy")
        self.assertEqual(p2_zero_rep["budget_summary"]["total_tokens"], 45000)
        self.assertTrue(any("whole-trial proxy" in n for n in p2_zero_row["pass1"]["notes"]))

        # 5. PRRT_kwDOV7_xSs7Gjhgc: reject Defender measurements contradicting defender_skipped=true.
        contradictory_skip = {
            "defender_skipped": True,
            "draft_findings": 2,
            "kept_findings": 1,
            "disproved_findings": 1,
            "false_positive_drafts": 1,
            "false_positive_kept": 0,
            "true_positive_drafts": 1,
            "true_positive_kept": 1,
        }
        self.assertEqual(
            qm._extract_valid_defender_counts(contradictory_skip, is_clean=False, findings_count=1),
            (None, None),
        )
        self.assertEqual(
            qm._extract_valid_defender_counts(
                {"defender_skipped": "true", "false_positive_drafts": 1, "false_positive_kept": 0},
                is_clean=False,
                findings_count=0,
            ),
            (None, None),
        )
        contra_rep = qm.score_qualification_trials(
            [
                {
                    **p2_zero_trial,
                    "attempt_id": "contra-skip-1",
                    "findings": [{"file": "x.go", "line": 1, "severity": "High", "category": "bug", "title": "t", "explanation": "e"}],
                    "pass3": contradictory_skip,
                }
            ],
            manifest=qual_manifest,
        )
        contra_p3 = contra_rep["scorecard"][0]["pass3"]
        self.assertIsNone(contra_p3["fp_suppression_rate"])
        self.assertIsNone(contra_p3["tp_preservation_rate"])

        # 6. PRRT_kwDOV7_xSs7Gjhge: reject nonempty --reasoning-effort on agy/claude; allow model-only.
        with tempfile.TemporaryDirectory(prefix="cr_effort_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=1)
            for unsupported_backend in ("agy", "claude"):
                with self.assertRaises(ValueError):
                    rre.build_backend_invocation(
                        backend=unsupported_backend,
                        model="some-model",
                        arm="arm0_diff_only",
                        workdir=td_path,
                        prompt="hi",
                        td_path=td_path / f"tmp_{unsupported_backend}",
                        reasoning_effort="medium",
                    )
                with self.assertRaises(SystemExit) as ctx:
                    rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--backend",
                            unsupported_backend,
                            "--model",
                            "some-model",
                            "--reasoning-effort",
                            "medium",
                            "--dry-run",
                            "--out",
                            str(td_path / f"out_{unsupported_backend}.json"),
                        ]
                    )
                self.assertIn("only supported for backends", str(ctx.exception))
                # Model-only run without --reasoning-effort succeeds.
                with redirect_stdout(io.StringIO()):
                    rc_ok = rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--backend",
                            unsupported_backend,
                            "--model",
                            "some-model",
                            "--dry-run",
                            "--out",
                            str(td_path / f"out_{unsupported_backend}_ok.json"),
                        ]
                    )
                self.assertEqual(rc_ok, 0)

        # 8. PRRT_kwDOV7_xSs7Gjhgj / PRRT_kwDOV7_xSs7GkFqJ: guard numeric conversions against
        #    unicode digits & overflow independently of PYTHONINTMAXSTRDIGITS.
        self.assertIsNone(rre._parse_nonneg_int("¹"))
        self.assertIsNone(rre._parse_nonneg_int("9" * 400))
        self.assertIsNone(rre._parse_nonneg_int("9" * 5000))
        self.assertIsNone(rre._parse_nonneg_int(10**400))
        self.assertEqual(rre._parse_nonneg_int("123"), 123)
        self.assertEqual(rre._parse_nonneg_int("0" * 5000 + "123"), 123)
        env_no_limit = dict(os.environ, PYTHONINTMAXSTRDIGITS="0")
        sub_check = subprocess.run(
            [
                sys.executable,
                "-c",
                (
                    "import sys; sys.path.insert(0, %r); import run_review_eval as rre; "
                    "assert rre._parse_nonneg_int('9' * 5000) is None; "
                    "assert rre._parse_nonneg_int('9' * 400) is None; "
                    "assert rre._parse_nonneg_int('123') == 123"
                )
                % str(CODE_REVIEW_DIR),
            ],
            env=env_no_limit,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(sub_check.returncode, 0, msg=sub_check.stderr)
        self.assertIsNone(rre._parse_nonneg_float(10**400))
        self.assertEqual(rre._parse_nonneg_float("1.25"), 1.25)

        class OverflowExitProc:
            returncode = 1

            def communicate(self, timeout=None):
                return ("stdout", "stderr")

            def kill(self):
                pass

            def wait(self, timeout=None):
                return 1

        with mock.patch.object(rre.subprocess, "Popen", return_value=OverflowExitProc()), mock.patch.object(
            rre, "_parse_claude_output", side_effect=OverflowError("int too large to convert to float")
        ):
            res_ov = rre.run_backend_cli(
                backend="claude", model="claude-sonnet-5-5", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_ov["ok"])
        self.assertTrue(res_ov["usage_unknown"])
        self.assertIn("usage parse error", res_ov["error"])

        # 9. PRRT_kwDOV7_xSs7Gjhgl (Major): preserve unknown_usage_stop across two consecutive
        #    resumes even when reservation is positive and token cap exceeds reservation.
        for extra_flags in ({}, {"token_usage_known": False}):
            with tempfile.TemporaryDirectory(prefix="cr_unk_resume_") as td:
                td_path = Path(td)
                manifest_path = _make_sample_manifest(td_path, count=2)
                out_path = td_path / "out.json"
                calls: list[str] = []

                def timeout_trial(**kwargs):
                    calls.append(kwargs["task"]["task_id"])
                    return {
                        "task": kwargs["task"],
                        "arm": kwargs["arm"],
                        "backend": kwargs["backend"],
                        "model": kwargs["model"],
                        "runner_bin": "",
                        "reasoning_effort": "",
                        "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                        "ok": False,
                        "error": "timed out after 240s",
                        "usage_unknown": True,
                        "summary": "",
                        "findings": [],
                        "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                        "wall_seconds": 240.0,
                        "total_tokens": 0,
                        "input_tokens": 0,
                        "output_tokens": 0,
                        "cost_usd": 0.0,
                        "num_turns": 0,
                        **extra_flags,
                    }

                with mock.patch.object(rre, "run_single_trial", side_effect=timeout_trial), redirect_stdout(io.StringIO()):
                    rc1 = rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--arms",
                            "arm6_layered_ci_complement",
                            "--model",
                            "gpt-6.2-medium",
                            "--max-total-tokens",
                            "200000",
                            "--est-tokens-per-trial",
                            "50000",
                            "--out",
                            str(out_path),
                        ]
                    )
                self.assertEqual(rc1, rre.BUDGET_STOP_EXIT_CODE)
                self.assertEqual(len(calls), 1)

                # Two consecutive resumes with cap well above the 50,000 reservation must BOTH stop.
                for resume_idx in (1, 2):
                    calls.clear()
                    with mock.patch.object(rre, "run_single_trial", side_effect=timeout_trial), redirect_stdout(io.StringIO()):
                        rc_r = rre.main(
                            [
                                "--manifest",
                                str(manifest_path),
                                "--arms",
                                "arm6_layered_ci_complement",
                                "--model",
                                "gpt-6.2-medium",
                                "--max-total-tokens",
                                "200000",
                                "--est-tokens-per-trial",
                                "50000",
                                "--resume",
                                "--out",
                                str(out_path),
                            ]
                        )
                    self.assertEqual(rc_r, rre.BUDGET_STOP_EXIT_CODE, f"extra_flags={extra_flags} resume={resume_idx}")
                    self.assertEqual(calls, [], f"extra_flags={extra_flags} resume={resume_idx}")
                    saved_r = json.loads(out_path.read_text(encoding="utf-8"))
                    self.assertTrue(saved_r["budget_summary"]["budget_stopped"])
                    self.assertIn("unknown_usage_stop", saved_r["budget_summary"]["budget_stop_reason"])

        # 10. PRRT_kwDOV7_xSs7Gjhgm: dry-run shows quota stops already known from resumed checkpoint.
        with tempfile.TemporaryDirectory(prefix="cr_dry_stop_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            manifest_obj = json.loads(manifest_path.read_text(encoding="utf-8"))
            out_path = td_path / "resumed.json"
            out_path.write_text(
                json.dumps(
                    {
                        "run_id": "prior-1",
                        "prior_budget_charges": [
                            {
                                "attempt_id": "p-1",
                                "arm": "arm6_layered_ci_complement",
                                "task_id": manifest_obj["tasks"][0]["task_id"],
                                "ok": False,
                                "budget_charged_tokens": 50000,
                                "budget_charged_cost_usd": 0.25,
                                "usage_unknown": False,
                            }
                        ],
                        "arms": {},
                    }
                ),
                encoding="utf-8",
            )
            buf = io.StringIO()
            with redirect_stdout(buf):
                rc_dr = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-total-tokens",
                        "50000",
                        "--resume",
                        "--dry-run",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc_dr, 0)
            out_txt = buf.getvalue()
            self.assertIn("cached_tokens=50000", out_txt)
            self.assertIn("eligible_to_launch=0", out_txt)
            self.assertIn("quota_stop=true", out_txt)
            self.assertIn("NOT eligible to launch", out_txt)
            self.assertIn(manifest_obj["tasks"][0]["task_id"], out_txt)

        # 11. PRRT_kwDOV7_xSs7Gjhgq: reject directory --out before paid work; keep dry-run read-only
        #     and preserve existing checkpoint on resume preflight.
        with tempfile.TemporaryDirectory(prefix="cr_out_val_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=1)
            dir_out = td_path / "existing_dir"
            dir_out.mkdir()
            with mock.patch.object(rre, "run_single_trial") as mocked:
                with self.assertRaises(SystemExit) as ctx:
                    rre.main(
                        [
                            "--manifest",
                            str(manifest_path),
                            "--arms",
                            "arm6_layered_ci_complement",
                            "--model",
                            "gpt-6.2-medium",
                            "--out",
                            str(dir_out),
                        ]
                    )
            self.assertIn("not a directory", str(ctx.exception))
            mocked.assert_not_called()

            # Dry-run must NOT create missing parent directories.
            missing_parent_out = td_path / "new_parent" / "plan.json"
            with redirect_stdout(io.StringIO()):
                rc_ro = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--dry-run",
                        "--out",
                        str(missing_parent_out),
                    ]
                )
            self.assertEqual(rc_ro, 0)
            self.assertFalse(missing_parent_out.parent.exists())

            # Resume dry-run preflight preserves existing checkpoint contents untouched.
            existing_cp = td_path / "keep.json"
            sentinel = json.dumps({"run_id": "keep-me", "arms": {}, "prior_budget_charges": []}) + "\n"
            existing_cp.write_text(sentinel, encoding="utf-8")
            with redirect_stdout(io.StringIO()):
                rc_keep = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--resume",
                        "--dry-run",
                        "--out",
                        str(existing_cp),
                    ]
                )
            self.assertEqual(rc_keep, 0)
            self.assertEqual(existing_cp.read_text(encoding="utf-8"), sentinel)

        # 12. PRRT_kwDOV7_xSs7Gjhgu: Decimal precision stops after 10 x $0.01 charges at --max-cost-usd 0.10.
        with tempfile.TemporaryDirectory(prefix="cr_decimal_cap_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=12)
            out_path = td_path / "decimal.json"
            calls = []

            def penny_trial(**kwargs):
                calls.append(kwargs["task"]["task_id"])
                return {
                    "task": kwargs["task"],
                    "arm": kwargs["arm"],
                    "backend": kwargs["backend"],
                    "model": kwargs["model"],
                    "runner_bin": "",
                    "reasoning_effort": "",
                    "treedb_bin_fp": rre.treedb_bin_fingerprint(kwargs["treedb_bin"]),
                    "ok": True,
                    "error": "",
                    "summary": "ok",
                    "findings": [],
                    "citation_check": {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0},
                    "wall_seconds": 1.0,
                    "total_tokens": 100,
                    "input_tokens": 80,
                    "output_tokens": 20,
                    "cost_usd": 0.01,
                    "num_turns": 1,
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=penny_trial), redirect_stdout(io.StringIO()):
                rc_d1 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-prs",
                        "12",
                        "--max-cost-usd",
                        "0.10",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc_d1, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(len(calls), 10)
            saved_d1 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertAlmostEqual(saved_d1["budget_summary"]["total_cost_usd"], 0.10, places=6)

            # Resume with same checkpoint (10 x $0.01 loaded from JSON) must also stop before trial 11.
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=penny_trial), redirect_stdout(io.StringIO()):
                rc_d2 = rre.main(
                    [
                        "--manifest",
                        str(manifest_path),
                        "--arms",
                        "arm6_layered_ci_complement",
                        "--model",
                        "gpt-6.2-medium",
                        "--max-prs",
                        "12",
                        "--max-cost-usd",
                        "0.10",
                        "--resume",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc_d2, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])

    def test_resume_preserves_token_based_cost_estimate_for_codex_agy(self):
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            manifest_path = td_path / "m.json"
            out_path = td_path / "out.json"
            tasks = [
                {
                    "task_id": f"repo__t{i}",
                    "repo": "org/repo",
                    "pr_number": i,
                    "base_sha": "a" * 40,
                    "head_sha": "b" * 40,
                    "is_clean_control": True,
                }
                for i in range(2)
            ]
            manifest_path.write_text(json.dumps({"tasks": tasks}), encoding="utf-8")

            calls = []

            def codex_trial(task, arm, **kwargs):
                calls.append(task["task_id"])
                return {
                    "task_id": task["task_id"],
                    "task": task,
                    "arm": arm,
                    "backend": "codex",
                    "prompt_fp": rre.prompt_template_fingerprint(arm),
                    "model": "gpt-6.2-medium",
                    "ok": True,
                    "total_tokens": 1000,
                    "input_tokens": 800,
                    "output_tokens": 200,
                    "cost_usd": 0.0,
                    "wall_seconds": 1.0,
                    "token_usage_known": True,
                    "cost_usage_known": False,
                    "usage_unknown": False,
                    "findings": [],
                    "pass1": {"valid_json": True, "layers": [], "claims": []},
                    "pass2": {"tokens": 0},
                    "pass3": {"defender_skipped": True, "drafts_total": 0, "suppressed_count": 0, "retained_count": 0},
                }

            # Initial run: complete only task 0 via max-prs 1 under --max-cost-usd 10.
            with mock.patch.object(rre, "run_single_trial", side_effect=codex_trial), redirect_stdout(io.StringIO()):
                rc1 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "codex",
                        "--model", "gpt-6.2-medium",
                        "--max-prs", "1",
                        "--max-cost-usd", "10.0",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc1, 0)
            self.assertEqual(calls, ["repo__t0"])

            # Resume with max-prs 2 under --max-cost-usd 10: must launch task 1 instead of unknown_usage_stop.
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=codex_trial), redirect_stdout(io.StringIO()):
                rc2 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "codex",
                        "--model", "gpt-6.2-medium",
                        "--max-prs", "2",
                        "--max-cost-usd", "10.0",
                        "--resume",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc2, 0)
            self.assertEqual(calls, ["repo__t1"])

    def test_issue_631_precision_and_long_out_basename(self):
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            manifest_path = td_path / "m.json"
            tasks = [
                {
                    "task_id": f"repo__p{i}",
                    "repo": "org/repo",
                    "pr_number": i,
                    "base_sha": "a" * 40,
                    "head_sha": "b" * 40,
                    "is_clean_control": True,
                }
                for i in range(2)
            ]
            manifest_path.write_text(json.dumps({"tasks": tasks}), encoding="utf-8")

            # 1) Full Decimal precision must survive conversion to prior_budget_charges across resumes.
            out_prec = td_path / "prec.json"
            calls = []

            def sub_microdollar_fail(task, arm, **kwargs):
                calls.append(task["task_id"])
                return {
                    "task_id": task["task_id"],
                    "arm": arm,
                    "model": "claude-sonnet-4-5",
                    "ok": False,
                    "error": "boom",
                    "total_tokens": 0,
                    "input_tokens": 0,
                    "output_tokens": 0,
                    "cost_usd": 0.0100004,
                    "wall_seconds": 0.5,
                    "token_usage_known": False,
                    "cost_usage_known": True,
                    "usage_unknown": False,
                    "findings": [],
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=sub_microdollar_fail), redirect_stdout(io.StringIO()):
                rc1 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet-4-5",
                        "--max-prs", "2",
                        "--max-cost-usd", "0.0100004",
                        "--out", str(out_prec),
                    ]
                )
            self.assertEqual(rc1, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, ["repo__p0"])

            # Resume 1 moves repo__p0 into prior_budget_charges; must keep exact 0.0100004 and stop.
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=sub_microdollar_fail), redirect_stdout(io.StringIO()):
                rc2 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet-4-5",
                        "--max-prs", "2",
                        "--max-cost-usd", "0.0100004",
                        "--resume",
                        "--out", str(out_prec),
                    ]
                )
            self.assertEqual(rc2, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            saved = json.loads(out_prec.read_text(encoding="utf-8"))
            self.assertEqual(saved["prior_budget_charges"][0]["budget_charged_cost_usd"], 0.0100004)

            # Resume 2 reads prior_budget_charges and must still stop without launching.
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=sub_microdollar_fail), redirect_stdout(io.StringIO()):
                rc3 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet-4-5",
                        "--max-prs", "2",
                        "--max-cost-usd", "0.0100004",
                        "--resume",
                        "--out", str(out_prec),
                    ]
                )
            self.assertEqual(rc3, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])

            # 2) Valid long basename (234 chars) must pass preflight AND save_checkpoint without ENAMETOOLONG.
            long_out = td_path / ("x" * 234 + ".json")
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=sub_microdollar_fail), redirect_stdout(io.StringIO()):
                rc_long = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet-4-5",
                        "--max-prs", "1",
                        "--max-cost-usd", "1.0",
                        "--out", str(long_out),
                    ]
                )
            self.assertEqual(rc_long, 0)
            self.assertTrue(long_out.exists())

    def test_issue_630_remaining_parser_and_scorer_edge_cases(self) -> None:
        # 1. PRRT_kwDOV7_xSs7GkNzl: present-but-malformed token counter alongside valid counter
        #    must yield unknown usage (including on nonzero backend exit) and stop under quota.
        mixed_codex_stdout = "\n".join(
            [
                json.dumps(
                    {
                        "type": "item.completed",
                        "item": {"type": "agent_message", "text": '{"summary":"ok","findings":[]}'},
                    }
                ),
                json.dumps(
                    {
                        "type": "turn.completed",
                        "usage": {"input_tokens": "９００００", "output_tokens": 10},
                    }
                ),
            ]
        )
        parsed_codex = rre._parse_codex_output(mixed_codex_stdout, 1.0)
        self.assertFalse(parsed_codex["token_usage_known"])
        self.assertTrue(parsed_codex["usage_unknown"])

        class MixedExitProc:
            returncode = 1

            def communicate(self, timeout=None):
                return (mixed_codex_stdout, "boom")

            def kill(self):
                pass

            def wait(self, timeout=None):
                return 1

        with mock.patch.object(rre.subprocess, "Popen", return_value=MixedExitProc()):
            res_mixed = rre.run_backend_cli(
                backend="codex", model="gpt-5", arm="arm0_diff_only", workdir=Path("."), prompt="hi"
            )
        self.assertFalse(res_mixed["ok"])
        self.assertFalse(res_mixed["token_usage_known"])
        self.assertTrue(res_mixed["usage_unknown"])

        # Same check for agy and claude mixed valid/invalid counters.
        agy_mixed = json.dumps(
            {
                "status": "SUCCESS",
                "response": "{}",
                "usage": {"input_tokens": "９００００", "output_tokens": 10, "total_tokens": 10},
            }
        )
        parsed_agy = rre._parse_agy_output(agy_mixed, 1.0)
        self.assertFalse(parsed_agy["token_usage_known"])
        self.assertTrue(parsed_agy["usage_unknown"])

        claude_mixed = json.dumps(
            {
                "is_error": False,
                "result": "{}",
                "usage": {"input_tokens": "９００００", "output_tokens": 10},
                "total_cost_usd": 0.0,
            }
        )
        parsed_claude = rre._parse_claude_output(claude_mixed, 1.0)
        self.assertFalse(parsed_claude["token_usage_known"])
        self.assertTrue(parsed_claude["usage_unknown"])

        # Under active quota, a mixed invalid-counter trial must reserve and stop before task 2.
        with tempfile.TemporaryDirectory(prefix="issue630_mixed_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "mixed.json"
            calls: list[str] = []

            def run_mixed(**kw):
                calls.append(kw["task"]["task_id"])
                return {
                    "attempt_id": f"att-{len(calls)}",
                    "task": kw["task"],
                    "arm": kw["arm"],
                    "backend": kw["backend"],
                    "model": kw["model"],
                    "ok": False,
                    "error": "rc=1",
                    "findings": [],
                    "wall_seconds": 1.0,
                    "total_tokens": parsed_codex["total_tokens"],
                    "input_tokens": parsed_codex["input_tokens"],
                    "output_tokens": parsed_codex["output_tokens"],
                    "usage_unknown": parsed_codex["usage_unknown"],
                    "token_usage_known": parsed_codex["token_usage_known"],
                    "cost_usage_known": parsed_codex["cost_usage_known"],
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=run_mixed), redirect_stdout(io.StringIO()):
                rc = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "codex",
                        "--model", "gpt-5",
                        "--max-prs", "2",
                        "--max-total-tokens", "500000",
                        "--est-tokens-per-trial", "25000",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(len(calls), 1)
            saved = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved["budget_summary"]["reserved_tokens"], 25000)

        # 2. PRRT_kwDOV7_xSs7GkNzn / PRRT_kwDOV7_xSs7GkXmJ: 400-digit ASCII input_tokens must not
        #    overflow estimate_trial_cost_usd and must persist an unknown-usage checkpoint.
        huge_codex_stdout = "\n".join(
            [
                json.dumps(
                    {
                        "type": "item.completed",
                        "item": {"type": "agent_message", "text": '{"summary":"ok","findings":[]}'},
                    }
                ),
                json.dumps(
                    {
                        "type": "turn.completed",
                        "usage": {"input_tokens": "9" * 400, "output_tokens": 10},
                    }
                ),
            ]
        )
        parsed_huge = rre._parse_codex_output(huge_codex_stdout, 1.0)
        self.assertFalse(parsed_huge["token_usage_known"])
        self.assertTrue(parsed_huge["usage_unknown"])
        self.assertEqual(parsed_huge["input_tokens"], 0)
        # Also verify oversized raw int fails closed.
        parsed_huge_int = rre._parse_agy_output(
            json.dumps({"status": "SUCCESS", "response": "{}", "usage": {"input_tokens": 10**400, "output_tokens": 5}}),
            1.0,
        )
        self.assertFalse(parsed_huge_int["token_usage_known"])
        self.assertTrue(parsed_huge_int["usage_unknown"])

        with tempfile.TemporaryDirectory(prefix="issue630_huge400_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "huge400.json"

            def run_huge(**kw):
                return {
                    "attempt_id": "att-huge-400",
                    "task": kw["task"],
                    "arm": kw["arm"],
                    "backend": kw["backend"],
                    "model": kw["model"],
                    "ok": True,
                    "error": "",
                    "findings": [],
                    "wall_seconds": 1.0,
                    "total_tokens": parsed_huge["total_tokens"],
                    "input_tokens": parsed_huge["input_tokens"],
                    "output_tokens": parsed_huge["output_tokens"],
                    "usage_unknown": parsed_huge["usage_unknown"],
                    "token_usage_known": parsed_huge["token_usage_known"],
                    "cost_usage_known": parsed_huge["cost_usage_known"],
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=run_huge), redirect_stdout(io.StringIO()):
                rc_huge = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "codex",
                        "--model", "gpt-5",
                        "--max-prs", "2",
                        "--max-cost-usd", "5.0",
                        "--est-tokens-per-trial", "20000",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc_huge, rre.BUDGET_STOP_EXIT_CODE)
            self.assertTrue(out_path.exists())
            saved_huge = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved_huge["budget_summary"]["unknown_usage_trials"], 1)
            self.assertEqual(saved_huge["budget_summary"]["reserved_tokens"], 20000)

        # 3. PRRT_kwDOV7_xSs7GkXmI: legacy cost-only prior charge keeps cost_usage_known=True
        #    when switching from --max-total-tokens to --max-cost-usd across two resumes.
        with tempfile.TemporaryDirectory(prefix="issue630_cost_only_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=1)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            out_path = td_path / "cost_only.json"
            out_path.write_text(
                json.dumps(
                    {
                        "run_id": "r0",
                        "manifest": str(manifest_path),
                        "backend": "claude",
                        "model": "claude-sonnet",
                        "prior_budget_charges": [
                            {
                                "attempt_id": "legacy-cost-1",
                                "arm": "arm6_layered_ci_complement",
                                "task_id": manifest["tasks"][0]["task_id"],
                                "ok": False,
                                "budget_charged_tokens": 0,
                                "budget_charged_cost_usd": 0.30,
                                "usage_unknown": False,
                            }
                        ],
                        "arms": {"arm6_layered_ci_complement": []},
                    }
                ),
                encoding="utf-8",
            )
            calls: list[str] = []

            def succeed_claude(**kw):
                calls.append(kw["task"]["task_id"])
                return {
                    "attempt_id": "att-ok-2",
                    "task": kw["task"],
                    "arm": kw["arm"],
                    "backend": kw["backend"],
                    "model": kw["model"],
                    "prompt_fp": rre.prompt_template_fingerprint(kw["arm"]),
                    "ok": True,
                    "error": "",
                    "findings": [],
                    "wall_seconds": 1.0,
                    "total_tokens": 1000,
                    "input_tokens": 800,
                    "output_tokens": 200,
                    "cost_usd": 0.05,
                    "token_usage_known": True,
                    "cost_usage_known": True,
                }

            # Resume 1 with token cap stops and records inferred usage-known flags.
            with mock.patch.object(rre, "run_single_trial", side_effect=succeed_claude), redirect_stdout(io.StringIO()):
                rc_tok = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet",
                        "--max-total-tokens", "200000",
                        "--est-tokens-per-trial", "50000",
                        "--resume",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc_tok, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            cp1 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertIs(cp1["prior_budget_charges"][0]["token_usage_known"], False)
            self.assertIs(cp1["prior_budget_charges"][0]["cost_usage_known"], True)

            # Resume 2 with cost-only cap must proceed using the recorded $0.30 charge.
            with mock.patch.object(rre, "run_single_trial", side_effect=succeed_claude), redirect_stdout(io.StringIO()):
                rc_cost = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet",
                        "--max-cost-usd", "10",
                        "--resume",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc_cost, 0)
            self.assertEqual(calls, [manifest["tasks"][0]["task_id"]])
            cp2 = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertAlmostEqual(cp2["budget_summary"]["cached_cost_usd"], 0.30, places=6)

            # Same guarantee when a legacy cost-only *trial* in arms is moved into prior_budget_charges.
            out_trial = td_path / "cost_only_trial.json"
            out_trial.write_text(
                json.dumps(
                    {
                        "run_id": "r-trial-0",
                        "manifest": str(manifest_path),
                        "backend": "claude",
                        "model": "claude-sonnet",
                        "arms": {
                            "arm6_layered_ci_complement": [
                                {
                                    "attempt_id": "legacy-trial-cost-1",
                                    "run_id": "r-trial-0",
                                    "arm": "arm6_layered_ci_complement",
                                    "backend": "claude",
                                    "model": "claude-sonnet",
                                    "task": manifest["tasks"][0],
                                    "ok": False,
                                    "total_tokens": 0,
                                    "cost_usd": 0.30,
                                    "usage_unknown": False,
                                    "findings": [],
                                }
                            ]
                        },
                    }
                ),
                encoding="utf-8",
            )
            calls.clear()
            with mock.patch.object(rre, "run_single_trial", side_effect=succeed_claude), redirect_stdout(io.StringIO()):
                rc_t1 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet",
                        "--max-total-tokens", "200000",
                        "--est-tokens-per-trial", "50000",
                        "--resume",
                        "--out", str(out_trial),
                    ]
                )
            self.assertEqual(rc_t1, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(calls, [])
            cpt1 = json.loads(out_trial.read_text(encoding="utf-8"))
            self.assertIs(cpt1["prior_budget_charges"][0]["token_usage_known"], False)
            self.assertIs(cpt1["prior_budget_charges"][0]["cost_usage_known"], True)
            with mock.patch.object(rre, "run_single_trial", side_effect=succeed_claude), redirect_stdout(io.StringIO()):
                rc_t2 = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet",
                        "--max-cost-usd", "10",
                        "--resume",
                        "--out", str(out_trial),
                    ]
                )
            self.assertEqual(rc_t2, 0)
            self.assertEqual(calls, [manifest["tasks"][0]["task_id"]])
            cpt2 = json.loads(out_trial.read_text(encoding="utf-8"))
            self.assertAlmostEqual(cpt2["budget_summary"]["cached_cost_usd"], 0.30, places=6)

        # 4. PRRT_kwDOV7_xSs7GkFpw: reject explicit defender_skipped: null while allowing omitted key.
        fp_null, tp_null = qm._extract_valid_defender_counts(
            {"defender_skipped": None, "false_positive_drafts": 1, "false_positive_kept": 0},
            is_clean=True,
            findings_count=0,
        )
        self.assertIsNone(fp_null)
        self.assertIsNone(tp_null)
        fp_omit, _ = qm._extract_valid_defender_counts(
            {"false_positive_drafts": 1, "false_positive_kept": 0},
            is_clean=True,
            findings_count=0,
        )
        self.assertEqual(fp_omit, (1, 0))

        # 5. PRRT_kwDOV7_xSs7GkFp1: title wording must not override an explicit production category.
        self.assertFalse(
            qm._is_missing_test_finding(
                {
                    "category": "bug",
                    "title": "Missing test database credentials crash startup",
                    "explanation": "Startup panics when test database credentials are absent.",
                }
            )
        )
        self.assertTrue(
            qm._is_missing_test_finding(
                {
                    "category": "",
                    "title": "Missing regression test for rollover fence",
                    "explanation": "No test covers this.",
                }
            )
        )
        self.assertTrue(
            qm._is_missing_test_finding(
                {
                    "category": "test_gap",
                    "title": "Unrelated title",
                    "explanation": "Add unit test.",
                }
            )
        )
        matched_prod, _ = qm._match_goldens_for_trial(
            [
                {
                    "file": "app/startup.go",
                    "category": "bug",
                    "comment": "Missing test database credentials crash startup during initialization.",
                }
            ],
            [
                {
                    "file": "app/startup.go",
                    "category": "bug",
                    "title": "Missing test database credentials crash startup",
                    "explanation": "Startup crashes when test database credentials are missing during initialization.",
                }
            ],
        )
        self.assertEqual(matched_prod, {0})

        # 6. PRRT_kwDOV7_xSs7GkFp3: keep original precision when merging prior charge.
        merged_t = qm._merge_prior_charge_onto_trial(
            {"attempt_id": "a1", "cost_usd": 0.01, "total_tokens": 100},
            {"attempt_id": "a1", "budget_charged_cost_usd": 0.0100501, "budget_charged_tokens": 100},
        )
        self.assertEqual(merged_t["budget_charged_cost_usd"], 0.0100501)
        self.assertEqual(round(merged_t["budget_charged_cost_usd"], 4), 0.0101)

        # 7. PRRT_kwDOV7_xSs7GkFp7: superseded clean success with stale prompt_fp must NOT be
        #    mixed into current-prompt metrics, while keeping its budget charge.
        qual_manifest = json.loads((pc.DEFAULT_MANIFESTS_DIR / "qualify_n8.json").read_text(encoding="utf-8"))
        clean_task = next(t for t in qual_manifest["tasks"] if t["is_clean"])
        cp_old = {
            "run_id": "run-old",
            "model": "cand-x",
            "reasoning_effort": "medium",
            "arms": {
                "arm6_layered_ci_complement": [
                    {
                        "attempt_id": "ok-old-prompt",
                        "run_id": "run-old",
                        "task": clean_task,
                        "prompt_fp": "fp-v1",
                        "ok": True,
                        "wall_seconds": 1.0,
                        "total_tokens": 5000,
                        "cost_usd": 0.05,
                        "findings": [],
                    }
                ]
            },
        }
        cp_new = {
            "run_id": "run-new",
            "resumed_from_run_id": "run-old",
            "model": "cand-x",
            "reasoning_effort": "medium",
            "prior_budget_charges": [
                {
                    "attempt_id": "ok-old-prompt",
                    "run_id": "run-old",
                    "arm": "arm6_layered_ci_complement",
                    "task_id": clean_task["task_id"],
                    "prompt_fp": "fp-v1",
                    "ok": True,
                    "budget_charged_tokens": 5000,
                    "budget_charged_cost_usd": 0.05,
                }
            ],
            "arms": {
                "arm6_layered_ci_complement": [
                    {
                        "attempt_id": "ok-new-prompt",
                        "run_id": "run-new",
                        "task": clean_task,
                        "prompt_fp": "fp-v2",
                        "ok": True,
                        "wall_seconds": 1.0,
                        "total_tokens": 6000,
                        "cost_usd": 0.06,
                        "findings": [{"title": "FP", "file": "a.go", "explanation": "bad"}],
                    }
                ]
            },
        }
        rec_trials, rec_priors = qm.reconcile_checkpoint_payloads([cp_old, cp_new])
        self.assertEqual([t["attempt_id"] for t in rec_trials], ["ok-new-prompt"])
        self.assertEqual([p["attempt_id"] for p in rec_priors], ["ok-old-prompt"])
        rep_fp = qm.score_qualification_trials(rec_trials, manifest=qual_manifest, prior_budget_charges=rec_priors)
        self.assertEqual(rep_fp["scorecard"][0]["pass3"]["clean_pr_total"], 1)
        self.assertEqual(rep_fp["scorecard"][0]["pass3"]["clean_pr_fp_rate"], 1.0)
        self.assertEqual(rep_fp["budget_summary"]["total_tokens"], 11000)

        # Also verify run_review_eval persists prompt_fp on superseded prior_budget_charges entries.
        with tempfile.TemporaryDirectory(prefix="issue630_prompt_fp_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=1)
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            out_path = td_path / "pfp.json"
            out_path.write_text(
                json.dumps(
                    {
                        "run_id": "r-prev",
                        "manifest": str(manifest_path),
                        "backend": "claude",
                        "model": "claude-sonnet",
                        "arms": {
                            "arm6_layered_ci_complement": [
                                {
                                    "attempt_id": "old-att",
                                    "run_id": "r-prev",
                                    "arm": "arm6_layered_ci_complement",
                                    "backend": "claude",
                                    "model": "claude-sonnet",
                                    "prompt_fp": "stale-prompt-fp",
                                    "task": manifest["tasks"][0],
                                    "ok": True,
                                    "total_tokens": 1000,
                                    "cost_usd": 0.01,
                                    "findings": [],
                                }
                            ]
                        },
                    }
                ),
                encoding="utf-8",
            )
            with mock.patch.object(rre, "run_single_trial", side_effect=lambda **kw: {
                "attempt_id": "new-att",
                "task": kw["task"],
                "arm": kw["arm"],
                "backend": kw["backend"],
                "model": kw["model"],
                "prompt_fp": rre.prompt_template_fingerprint(kw["arm"]),
                "ok": True,
                "error": "",
                "findings": [],
                "wall_seconds": 1.0,
                "total_tokens": 500,
                "cost_usd": 0.01,
                "token_usage_known": True,
                "cost_usage_known": True,
            }), redirect_stdout(io.StringIO()):
                rc_pfp = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "claude",
                        "--model", "claude-sonnet",
                        "--resume",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc_pfp, 0)
            saved_pfp = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved_pfp["prior_budget_charges"][0]["prompt_fp"], "stale-prompt-fp")

        # 8. PRRT_kwDOV7_xSs7GkFp_: fractional pass2.tokens (e.g. 0.5) must be treated as unmeasured.
        rep_frac = qm.score_qualification_trials(
            [
                {
                    "model": "m-frac",
                    "reasoning_effort": "medium",
                    "arm": "arm6_layered_ci_complement",
                    "task": clean_task,
                    "ok": True,
                    "wall_seconds": 1.0,
                    "total_tokens": 1000,
                    "cost_usd": 0.01,
                    "findings": [],
                    "pass2": {"tokens": 0.5},
                }
            ],
            manifest=qual_manifest,
        )
        p2_frac = rep_frac["scorecard"][0]["pass2"]
        self.assertIsNone(p2_frac["pass2_tokens"])
        self.assertEqual(p2_frac["pass2_tokens_measured_trials"], 0)
        rep_whole = qm.score_qualification_trials(
            [
                {
                    "model": "m-whole",
                    "reasoning_effort": "medium",
                    "arm": "arm6_layered_ci_complement",
                    "task": clean_task,
                    "ok": True,
                    "wall_seconds": 1.0,
                    "total_tokens": 1000,
                    "cost_usd": 0.01,
                    "findings": [],
                    "pass2": {"tokens": 120.0},
                }
            ],
            manifest=qual_manifest,
        )
        p2_whole = rep_whole["scorecard"][0]["pass2"]
        self.assertEqual(p2_whole["pass2_tokens"], 120)
        self.assertEqual(p2_whole["pass2_tokens_measured_trials"], 1)

    def test_pr639_followup_review_fixes(self) -> None:
        # 1. PRRT_kwDOV7_xSs7GmCn3: AGY cumulative counters validated independently of total_tokens.
        agy_oversized = json.dumps(
            {
                "status": "SUCCESS",
                "response": "{}",
                "usage": {
                    "input_tokens": rre.MAX_TOKEN_COUNT,
                    "output_tokens": 1,
                    "total_tokens": 10,
                },
            }
        )
        parsed_agy_over = rre._parse_agy_output(agy_oversized, 1.0)
        self.assertFalse(parsed_agy_over["token_usage_known"])
        self.assertTrue(parsed_agy_over["usage_unknown"])
        self.assertEqual(parsed_agy_over["input_tokens"], 0)
        self.assertEqual(parsed_agy_over["output_tokens"], 0)
        self.assertEqual(parsed_agy_over["total_tokens"], 0)

        agy_understated = json.dumps(
            {
                "status": "SUCCESS",
                "response": "{}",
                "usage": {"input_tokens": 100, "output_tokens": 50, "total_tokens": 10},
            }
        )
        parsed_agy_under = rre._parse_agy_output(agy_understated, 1.0)
        self.assertFalse(parsed_agy_under["token_usage_known"])
        self.assertTrue(parsed_agy_under["usage_unknown"])
        self.assertEqual(parsed_agy_under["total_tokens"], 0)

        with tempfile.TemporaryDirectory(prefix="pr639_agy_over_") as td:
            td_path = Path(td)
            manifest_path = _make_sample_manifest(td_path, count=2)
            out_path = td_path / "agy_over.json"
            calls: list[str] = []

            def run_agy_over(**kw):
                calls.append(kw["task"]["task_id"])
                return {
                    "attempt_id": f"agy-over-{len(calls)}",
                    "task": kw["task"],
                    "arm": kw["arm"],
                    "backend": kw["backend"],
                    "model": kw["model"],
                    "ok": True,
                    "error": "",
                    "findings": [],
                    "wall_seconds": 1.0,
                    "total_tokens": parsed_agy_over["total_tokens"],
                    "input_tokens": parsed_agy_over["input_tokens"],
                    "output_tokens": parsed_agy_over["output_tokens"],
                    "usage_unknown": parsed_agy_over["usage_unknown"],
                    "token_usage_known": parsed_agy_over["token_usage_known"],
                    "cost_usage_known": parsed_agy_over["cost_usage_known"],
                }

            with mock.patch.object(rre, "run_single_trial", side_effect=run_agy_over), redirect_stdout(io.StringIO()):
                rc_agy = rre.main(
                    [
                        "--manifest", str(manifest_path),
                        "--arms", "arm6_layered_ci_complement",
                        "--treedb-bin", "",
                        "--backend", "agy",
                        "--model", "gemini-pro",
                        "--max-prs", "2",
                        "--max-total-tokens", "500000",
                        "--est-tokens-per-trial", "25000",
                        "--out", str(out_path),
                    ]
                )
            self.assertEqual(rc_agy, rre.BUDGET_STOP_EXIT_CODE)
            self.assertEqual(len(calls), 1)
            saved_agy = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(saved_agy["budget_summary"]["reserved_tokens"], 25000)

        # 2. PRRT_kwDOV7_xSs7GmCn4: Claude malformed tokens with valid USD charge continue under
        #    cost-only caps (both rc=0 and rc=1 exits) while still stopping under token caps.
        for returncode, is_error in ((0, False), (1, True)):
            stdout_payload = json.dumps(
                {
                    "is_error": is_error,
                    "result": "{}" if not is_error else "rate limited",
                    "usage": {"input_tokens": "９００００", "output_tokens": 10},
                    "total_cost_usd": 0.05,
                }
            )
            fake_proc = mock.MagicMock()
            fake_proc.returncode = returncode
            fake_proc.communicate.return_value = (stdout_payload, "err" if returncode else "")
            with mock.patch.object(rre, "build_backend_invocation", return_value=(["claude"], Path("."), {})), \
                 mock.patch.object(rre.subprocess, "Popen", return_value=fake_proc):
                res_claude = rre.run_backend_cli(
                    backend="claude",
                    model="claude-sonnet",
                    arm="arm0_diff_only",
                    workdir=Path("."),
                    prompt="hi",
                )
            self.assertEqual(res_claude["ok"], returncode == 0)
            self.assertFalse(res_claude["token_usage_known"])
            self.assertTrue(res_claude["cost_usage_known"])
            self.assertFalse(res_claude["usage_unknown"])
            self.assertAlmostEqual(res_claude["cost_usd"], 0.05, places=6)

            with tempfile.TemporaryDirectory(prefix=f"pr639_claude_rc{returncode}_") as td:
                td_path = Path(td)
                manifest_path = _make_sample_manifest(td_path, count=2)
                out_cost = td_path / "cost_only.json"
                out_tok = td_path / "tok_cap.json"
                calls = []

                def run_claude_bad_tok(**kw):
                    calls.append(kw["task"]["task_id"])
                    trial = {
                        "attempt_id": f"claude-{returncode}-{len(calls)}",
                        "task": kw["task"],
                        "arm": kw["arm"],
                        "backend": kw["backend"],
                        "model": kw["model"],
                        "ok": res_claude["ok"],
                        "error": res_claude.get("error", ""),
                        "findings": [],
                        "wall_seconds": 1.0,
                        "total_tokens": res_claude["total_tokens"],
                        "input_tokens": res_claude["input_tokens"],
                        "output_tokens": res_claude["output_tokens"],
                        "cost_usd": res_claude["cost_usd"],
                        "token_usage_known": res_claude["token_usage_known"],
                        "cost_usage_known": res_claude["cost_usage_known"],
                    }
                    if res_claude["usage_unknown"]:
                        trial["usage_unknown"] = True
                    return trial

                with mock.patch.object(rre, "run_single_trial", side_effect=run_claude_bad_tok), redirect_stdout(io.StringIO()):
                    rc_cost = rre.main(
                        [
                            "--manifest", str(manifest_path),
                            "--arms", "arm6_layered_ci_complement",
                            "--treedb-bin", "",
                            "--backend", "claude",
                            "--model", "claude-sonnet",
                            "--max-prs", "2",
                            "--max-cost-usd", "10.0",
                            "--out", str(out_cost),
                        ]
                    )
                self.assertEqual(rc_cost, 0)
                self.assertEqual(len(calls), 2)
                saved_cost = json.loads(out_cost.read_text(encoding="utf-8"))
                self.assertEqual(saved_cost["budget_summary"]["unknown_usage_trials"], 0)
                self.assertAlmostEqual(saved_cost["budget_summary"]["spent_cost_usd"], 0.10, places=6)

                calls.clear()
                with mock.patch.object(rre, "run_single_trial", side_effect=run_claude_bad_tok), redirect_stdout(io.StringIO()):
                    rc_tok = rre.main(
                        [
                            "--manifest", str(manifest_path),
                            "--arms", "arm6_layered_ci_complement",
                            "--treedb-bin", "",
                            "--backend", "claude",
                            "--model", "claude-sonnet",
                            "--max-prs", "2",
                            "--max-total-tokens", "500000",
                            "--est-tokens-per-trial", "25000",
                            "--out", str(out_tok),
                        ]
                    )
                self.assertEqual(rc_tok, rre.BUDGET_STOP_EXIT_CODE)
                self.assertEqual(len(calls), 1)
                saved_tok = json.loads(out_tok.read_text(encoding="utf-8"))
                self.assertEqual(saved_tok["budget_summary"]["unknown_usage_trials"], 1)

        # 3. PRRT_kwDOV7_xSs7GmCn5: missing/unrecognized category survives judge.normalize_findings
        #    so qualification matching still applies the missing-test title heuristic.
        normalized = jg.normalize_findings(
            {
                "findings": [
                    {
                        "file": "pkg/fence.go",
                        "line": 42,
                        "title": "Missing regression test for rollover fence counter wraparound",
                        "explanation": "Add a unit test covering rollover fence counter wraparound.",
                    },
                    {
                        "file": "pkg/fence.go",
                        "line": 42,
                        "category": "unrecognized_kind",
                        "title": "Missing regression test for rollover fence counter wraparound",
                        "explanation": "Add a unit test covering rollover fence counter wraparound.",
                    },
                    {
                        "file": "pkg/startup.go",
                        "line": 12,
                        "category": "bug",
                        "title": "Missing test database credentials crash startup",
                        "explanation": "Startup panics when test database credentials are absent.",
                    },
                ]
            }
        )
        self.assertEqual(normalized[0]["category"], "bug")
        self.assertIs(normalized[0]["category_explicit"], False)
        self.assertEqual(normalized[1]["category"], "bug")
        self.assertIs(normalized[1]["category_explicit"], False)
        self.assertEqual(normalized[2]["category"], "bug")
        self.assertIs(normalized[2]["category_explicit"], True)

        self.assertTrue(qm._is_missing_test_finding(normalized[0]))
        self.assertTrue(qm._is_missing_test_finding(normalized[1]))
        self.assertFalse(qm._is_missing_test_finding(normalized[2]))

        # Idempotent re-normalization preserves category_explicit=False.
        renormalized = jg.normalize_findings({"findings": normalized})
        self.assertIs(renormalized[0]["category_explicit"], False)
        self.assertIs(renormalized[2]["category_explicit"], True)

        test_gap_golden = [
            {
                "file": "pkg/fence.go",
                "category": "test_gap",
                "expected_label": "MISSING_TEST_PREDICTED_FAIL",
                "comment": "Missing regression test for rollover fence counter wraparound.",
            }
        ]
        matched_omitted, _ = qm._match_goldens_for_trial(test_gap_golden, [normalized[0]])
        matched_unknown, _ = qm._match_goldens_for_trial(test_gap_golden, [normalized[1]])
        self.assertEqual(matched_omitted, {0})
        self.assertEqual(matched_unknown, {0})

        matched_explicit_bug_vs_test, _ = qm._match_goldens_for_trial(
            [
                {
                    "file": "pkg/startup.go",
                    "category": "test_gap",
                    "expected_label": "MISSING_TEST_PREDICTED_FAIL",
                    "comment": "Missing test database credentials crash startup.",
                }
            ],
            [normalized[2]],
        )
        self.assertEqual(matched_explicit_bug_vs_test, set())

    def test_trial_identity_tuple_includes_backend(self) -> None:
        base = {
            "model": "gpt-6.3-astra",
            "reasoning_effort": "medium",
            "arm": "arm4_treedb_review_v2",
            "task_id": "t1",
            "prompt_fp": "pfp1",
            "runner_bin": "codex",
            "treedb_bin_fp": "bfp1",
        }
        a = dict(base, backend="codex")
        b = dict(base, backend="codex-alpha")
        self.assertNotEqual(qm._trial_identity_tuple(a), qm._trial_identity_tuple(b))
        active_by_slot = qm._build_active_identities_by_slot([b], set())
        self.assertFalse(qm._can_restore_superseded_ok(a, active_by_slot))
        self.assertTrue(qm._can_restore_superseded_ok(dict(b), active_by_slot))


if __name__ == "__main__":
    unittest.main()
