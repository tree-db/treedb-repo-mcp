#!/usr/bin/env python3
"""Offline unit tests for benchmarks/code-review/prepare_corpus.py and pinned manifests.

Zero network access required: all git repository preparation and zero-leakage
tests run against synthetic temporary git repositories in TemporaryDirectory.
"""

from __future__ import annotations

import copy
import gzip
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

CODE_REVIEW_DIR = Path(__file__).resolve().parent
if str(CODE_REVIEW_DIR) not in sys.path:
    sys.path.insert(0, str(CODE_REVIEW_DIR))

import prepare_corpus as pc  # noqa: E402


def _git(cwd: Path, *args: str, env_extra: dict[str, str] | None = None) -> str:
    env = pc._sanitized_git_env(
        {
            "GIT_AUTHOR_NAME": "Test Author",
            "GIT_AUTHOR_EMAIL": "test@example.com",
            "GIT_COMMITTER_NAME": "Test Committer",
            "GIT_COMMITTER_EMAIL": "test@example.com",
            **(env_extra or {}),
        }
    )
    proc = subprocess.run(
        [
            "git",
            "-C",
            str(cwd),
            "-c",
            "commit.gpgsign=false",
            "-c",
            "tag.gpgSign=false",
            *args,
        ],
        capture_output=True,
        text=True,
        env=env,
        check=True,
    )
    return proc.stdout.strip()


def _create_synthetic_origin(root: Path) -> dict[str, str]:
    """Create a synthetic local git repo with pre-PR, base, head, fix, and squash commits.

    Timeline:
      c0 (linked_commit_sha, ts=1700000000): stable.go + drifted.go v1
      c1 (base_sha,          ts=1700000100): modifies drifted.go -> v2
      c2 (head_sha,          ts=1700000200): adds feature.go with bug
      c3 (fix_sha,           ts=1700000300): fixes bug in feature.go + tag v-fix + branch post-fix
      c4 (squash_main_sha,   ts=1700000400): child of c1 (not c2) simulating squash-merge on main
    """
    origin = root / "origin.git"
    origin.mkdir(parents=True, exist_ok=True)
    _git(origin, "init", "-q", "-b", "main")
    # Allow fetching arbitrary commit SHAs from local file:// / path remote
    _git(origin, "config", "uploadpack.allowAnySHA1InWant", "true")

    (origin / "stable.go").write_text("package demo\nfunc StableInvariant() int { return 1 }\n", encoding="utf-8")
    (origin / "drifted.go").write_text("package demo\nfunc LegacyFlow() int { return 1 }\n", encoding="utf-8")
    _git(origin, "add", ".")
    _git(
        origin,
        "commit",
        "-q",
        "-m",
        "c0: initial",
        env_extra={"GIT_AUTHOR_DATE": "1700000000 +0000", "GIT_COMMITTER_DATE": "1700000000 +0000"},
    )
    c0 = _git(origin, "rev-parse", "HEAD")

    (origin / "drifted.go").write_text("package demo\nfunc ModernFlow() int { return 2 }\n", encoding="utf-8")
    _git(origin, "add", "drifted.go")
    _git(
        origin,
        "commit",
        "-q",
        "-m",
        "c1: refactor drifted.go",
        env_extra={"GIT_AUTHOR_DATE": "1700000100 +0000", "GIT_COMMITTER_DATE": "1700000100 +0000"},
    )
    c1 = _git(origin, "rev-parse", "HEAD")

    _git(origin, "checkout", "-q", "-b", "pr-branch")
    (origin / "feature.go").write_text("package demo\nfunc BuggyFeature(n int) int { return n - 1 }\n", encoding="utf-8")
    _git(origin, "add", "feature.go")
    _git(
        origin,
        "commit",
        "-q",
        "-m",
        "c2: add feature (pre-fix)",
        env_extra={"GIT_AUTHOR_DATE": "1700000200 +0000", "GIT_COMMITTER_DATE": "1700000200 +0000"},
    )
    c2 = _git(origin, "rev-parse", "HEAD")

    (origin / "feature.go").write_text("package demo\nfunc BuggyFeature(n int) int { return n + 1 }\n", encoding="utf-8")
    _git(origin, "add", "feature.go")
    _git(
        origin,
        "commit",
        "-q",
        "-m",
        "c3: fix off-by-one bug after review",
        env_extra={"GIT_AUTHOR_DATE": "1700000300 +0000", "GIT_COMMITTER_DATE": "1700000300 +0000"},
    )
    c3 = _git(origin, "rev-parse", "HEAD")
    _git(
        origin,
        "tag",
        "-a",
        "v-fix",
        "-m",
        "release after fix",
        c3,
        env_extra={"GIT_COMMITTER_DATE": "1700000301 +0000"},
    )

    _git(origin, "checkout", "-q", "main")
    (origin / "feature.go").write_text("package demo\nfunc BuggyFeature(n int) int { return n + 1 }\n", encoding="utf-8")
    _git(origin, "add", "feature.go")
    _git(
        origin,
        "commit",
        "-q",
        "-m",
        "c4: squash-merged PR with fix",
        env_extra={"GIT_AUTHOR_DATE": "1700000400 +0000", "GIT_COMMITTER_DATE": "1700000400 +0000"},
    )
    c4 = _git(origin, "rev-parse", "HEAD")

    return {
        "origin": str(origin),
        "c0": c0,
        "c1": c1,
        "c2": c2,
        "c3": c3,
        "c4": c4,
    }


class TestCheckedInManifests(unittest.TestCase):
    def test_validate_manifests_passes_with_exact_counts(self) -> None:
        summary = pc.validate_manifests(pc.DEFAULT_MANIFESTS_DIR)
        self.assertEqual(summary["martian_n20"], 20)
        self.assertEqual(summary["martian_n50"], 50)
        self.assertEqual(summary["martian_n50_golden_comments"], 173)
        self.assertEqual(summary["fresh_clean"], 20)
        self.assertEqual(summary["fresh_clean_bug"], 10)
        self.assertEqual(summary["fresh_clean_clean"], 10)
        self.assertEqual(summary["memory_drift"], 15)
        self.assertGreaterEqual(summary["memory_drift_active_rules"], 15)
        self.assertGreaterEqual(summary["memory_drift_stale_rules"], 10)

    def test_martian_n20_pilot_matches_deterministic_stratification(self) -> None:
        m50 = json.loads((pc.DEFAULT_MANIFESTS_DIR / "martian_n50_full.json").read_text(encoding="utf-8"))
        m20 = json.loads((pc.DEFAULT_MANIFESTS_DIR / "martian_n20_pilot.json").read_text(encoding="utf-8"))
        expected_pilot = pc.select_martian_pilot_tasks(m50["tasks"], per_group=4)
        self.assertEqual(m20["tasks"], expected_pilot)

        per_group: dict[str, int] = {}
        for t in m20["tasks"]:
            per_group[t["repo_group"]] = per_group.get(t["repo_group"], 0) + 1
        self.assertEqual(
            per_group,
            {"grafana": 4, "sentry": 4, "cal_dot_com": 4, "keycloak": 4, "discourse": 4},
        )

    def test_cli_validate_manifests_exit_zero(self) -> None:
        rc = pc.main(["--validate-manifests"])
        self.assertEqual(rc, 0)

    def test_mutated_manifests_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_dir = Path(tmp)
            shutil.copytree(pc.DEFAULT_MANIFESTS_DIR, tmp_dir / "manifests")
            mdir = tmp_dir / "manifests"

            # 1. Corrupt clean PR golden_comments (must be empty)
            fc_path = mdir / "fresh_and_clean_n20.json"
            fc_orig = json.loads(fc_path.read_text(encoding="utf-8"))
            fc_bad = copy.deepcopy(fc_orig)
            for t in fc_bad["tasks"]:
                if t["is_clean"]:
                    t["golden_comments"] = [{"comment": "Should not exist", "severity": "Low", "category": "bug"}]
                    break
            fc_path.write_text(json.dumps(fc_bad), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)

            # 2. Clean PR with changed_lines < 20 fails
            fc_bad2 = copy.deepcopy(fc_orig)
            for t in fc_bad2["tasks"]:
                if t["is_clean"]:
                    t["changed_lines"] = 12
                    break
            fc_path.write_text(json.dumps(fc_bad2), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)
            fc_path.write_text(json.dumps(fc_orig), encoding="utf-8")

            # 3. memory_drift with < 10 stale rules fails
            md_path = mdir / "memory_drift_n15.json"
            md_orig = json.loads(md_path.read_text(encoding="utf-8"))
            md_bad = copy.deepcopy(md_orig)
            for t in md_bad["tasks"]:
                t["memory_rules"] = [r for r in t["memory_rules"] if not r["stale_expected"]]
            md_path.write_text(json.dumps(md_bad), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)
            md_path.write_text(json.dumps(md_orig), encoding="utf-8")

            # 4. martian_n20 task diverged from martian_n50 fails
            m20_path = mdir / "martian_n20_pilot.json"
            m20_orig = json.loads(m20_path.read_text(encoding="utf-8"))
            m20_bad = copy.deepcopy(m20_orig)
            m20_bad["tasks"][0]["pr_title"] = "Tampered title"
            m20_path.write_text(json.dumps(m20_bad), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)

            # 5. Swapping a pilot task for a lower-ranked N=50 task in the same group fails stratification check
            m50_orig = json.loads((mdir / "martian_n50_full.json").read_text(encoding="utf-8"))
            pilot_ids = {t["task_id"] for t in m20_orig["tasks"]}
            alt_grafana = next(
                t for t in m50_orig["tasks"] if t["repo_group"] == "grafana" and t["task_id"] not in pilot_ids
            )
            m20_non_det = copy.deepcopy(m20_orig)
            m20_non_det["tasks"][0] = alt_grafana
            m20_path.write_text(json.dumps(m20_non_det), encoding="utf-8")
            with self.assertRaisesRegex(pc.CorpusError, "select_martian_pilot_tasks"):
                pc.validate_manifests(mdir)
            m20_path.write_text(json.dumps(m20_orig), encoding="utf-8")

            # 6. Unhashable/non-list manifest field types raise CorpusError (never TypeError)
            fc_types_bad = copy.deepcopy(fc_orig)
            fc_types_bad["tasks"][0]["fix_commit_shas"] = 1
            fc_types_bad["tasks"][0]["golden_comments"][0]["severity"] = []
            fc_types_bad["tasks"][0]["golden_comments"][0]["category"] = {}
            fc_path.write_text(json.dumps(fc_types_bad), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)
            fc_path.write_text(json.dumps(fc_orig), encoding="utf-8")

            md_nested = copy.deepcopy(md_orig)
            for t in md_nested["tasks"]:
                for r in t["memory_rules"]:
                    if r["stale_expected"]:
                        r["linked_paths"] = [["nested"]]
                        break
                else:
                    continue
                break
            md_path.write_text(json.dumps(md_nested), encoding="utf-8")
            with self.assertRaises(pc.CorpusError):
                pc.validate_manifests(mdir)
            md_path.write_text(json.dumps(md_orig), encoding="utf-8")

            # 7. Unsafe task_id (path separator or traversal) rejected during offline manifest validation
            for bad_tid in ("team/task", "..", "../escape"):
                fc_bad_tid = copy.deepcopy(fc_orig)
                fc_bad_tid["tasks"][0]["task_id"] = bad_tid
                fc_path.write_text(json.dumps(fc_bad_tid), encoding="utf-8")
                with self.assertRaisesRegex(pc.CorpusError, "unsafe task_id"):
                    pc.validate_manifests(mdir)
            fc_path.write_text(json.dumps(fc_orig), encoding="utf-8")


class TestPrepareReposAndZeroLeakage(unittest.TestCase):
    def _sample_task(self, repo_info: dict[str, str]) -> dict:
        return {
            "task_id": "synth__demo__1",
            "repo": "example/synth",
            "lang": "go",
            "pr_number": 1,
            "pr_title": "Add demo feature",
            "pr_url": "https://github.com/example/synth/pull/1",
            "base_sha": repo_info["c1"],
            "head_sha": repo_info["c2"],
            "fix_commit_shas": [repo_info["c3"], repo_info["c4"]],
            "is_clean": False,
            "golden_comments": [
                {
                    "comment": "BuggyFeature subtracts one instead of adding one, producing an off-by-one return value across callers in feature.go.",
                    "severity": "High",
                    "category": "bug",
                }
            ],
            "memory_rules": [
                {
                    "rule_id": "r_active",
                    "kind": "invariant",
                    "title": "Keep StableInvariant constant",
                    "body": "StableInvariant must always return 1.",
                    "linked_paths": ["stable.go"],
                    "linked_symbols": ["StableInvariant"],
                    "linked_commit_sha": repo_info["c1"],
                    "stale_expected": False,
                },
                {
                    "rule_id": "r_stale",
                    "kind": "decision",
                    "title": "LegacyFlow rule",
                    "body": "LegacyFlow must return 1.",
                    "linked_paths": ["drifted.go"],
                    "linked_symbols": ["LegacyFlow"],
                    "linked_commit_sha": repo_info["c0"],
                    "expected_changed_paths": ["drifted.go"],
                    "stale_expected": True,
                },
            ],
        }

    def test_prepare_repos_shallow_isolated_zero_leakage(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)

            manifest_path = tmp_path / "manifest.json"
            manifest_path.write_text(
                json.dumps({"schema_version": "1.0", "count": 1, "tasks": [task]}),
                encoding="utf-8",
            )
            repos_dir = tmp_path / "repos"

            prepared = pc.prepare_repos(
                manifest_path,
                repos_dir,
                repo_url_overrides={"example/synth": info["origin"]},
            )
            self.assertEqual(len(prepared), 1)
            checkout = prepared[0]

            # Exact HEAD == head_sha
            self.assertEqual(_git(checkout, "rev-parse", "HEAD"), info["c2"])
            # Zero refs, zero remotes
            self.assertEqual(_git(checkout, "for-each-ref"), "")
            self.assertEqual(_git(checkout, "remote"), "")
            # Diff base_sha..head_sha works
            diff_files = _git(checkout, "diff", "--name-only", f"{info['c1']}..{info['c2']}").splitlines()
            self.assertEqual(diff_files, ["feature.go"])
            # Stale drift diff linked_commit_sha..head_sha works
            drift_files = set(_git(checkout, "diff", "--name-only", f"{info['c0']}..{info['c2']}").splitlines())
            self.assertIn("drifted.go", drift_files)
            self.assertNotIn("stable.go", drift_files)
            # Post-head_sha fix commits are absent from git object DB
            self.assertFalse(pc._git_commit_exists(checkout, info["c3"]))
            self.assertFalse(pc._git_commit_exists(checkout, info["c4"]))

            # Validate passes with clean data_dir
            clean_data = tmp_path / "treedb_data"
            clean_data.mkdir()
            (clean_data / "index.bin").write_bytes(b"\x00\x01clean treedb index bytes\x00")
            res = pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task, data_dir=clean_data)
            self.assertTrue(res["ok"])

            # Idempotent re-run without --force reuses valid checkout without contacting origin
            orig_inode = checkout.stat().st_ino
            prepared_again = pc.prepare_repos(
                manifest_path,
                repos_dir,
                repo_url_overrides={"example/synth": str(tmp_path / "unavailable_origin.git")},
                force=False,
            )
            self.assertEqual(prepared_again, [checkout])
            self.assertEqual(prepared_again[0].stat().st_ino, orig_inode)

    def test_validate_zero_leakage_fails_on_wrong_head(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            checkout = pc.prepare_task_repo(
                task, tmp_path / "repos", repo_url_overrides={"example/synth": info["origin"]}
            )
            _git(checkout, "checkout", "--quiet", "--detach", info["c1"])
            with self.assertRaisesRegex(pc.LeakageError, "HEAD mismatch"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)

    def test_validate_zero_leakage_fails_on_post_head_branch_and_tag(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            # Task without fix_commit_shas so ref/history checks catch post-head commits directly
            task_no_fix_list = copy.deepcopy(task)
            task_no_fix_list["fix_commit_shas"] = []

            # Case A: descendant branch ref
            clone_a = tmp_path / "clone_a"
            _git(tmp_path, "clone", "-q", info["origin"], str(clone_a))
            _git(clone_a, "checkout", "--quiet", "--detach", info["c2"])
            with self.assertRaisesRegex(pc.LeakageError, "post-head_sha|non-ancestor|newer"):
                pc.validate_zero_leakage(clone_a, info["c1"], info["c2"], task_no_fix_list)

            # Case B: post-head annotated tag only
            clone_b = tmp_path / "clone_b"
            _git(tmp_path, "clone", "-q", info["origin"], str(clone_b))
            _git(clone_b, "checkout", "--quiet", "--detach", info["c2"])
            for ref in _git(clone_b, "for-each-ref", "--format=%(refname)").splitlines():
                if not ref.startswith("refs/tags/"):
                    _git(clone_b, "update-ref", "-d", ref)
            with self.assertRaisesRegex(pc.LeakageError, "refs/tags/v-fix"):
                pc.validate_zero_leakage(clone_b, info["c1"], info["c2"], task_no_fix_list)

            # Case C: unrelated newer commit (squash-merge on main)
            clone_c = tmp_path / "clone_c"
            _git(tmp_path, "clone", "-q", info["origin"], str(clone_c))
            _git(clone_c, "checkout", "--quiet", "--detach", info["c2"])
            for ref in _git(clone_c, "for-each-ref", "--format=%(refname)").splitlines():
                if ref != "refs/heads/main":
                    _git(clone_c, "update-ref", "-d", ref)
            with self.assertRaisesRegex(pc.LeakageError, "non-ancestor|newer"):
                pc.validate_zero_leakage(clone_c, info["c1"], info["c2"], task_no_fix_list)

    def test_validate_zero_leakage_fails_on_unreferenced_fix_commit_object(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            checkout = pc.prepare_task_repo(
                task, tmp_path / "repos", repo_url_overrides={"example/synth": info["origin"]}
            )
            # Fetch fix commit c3 then strip all refs so c3 is only in .git/objects
            _git(checkout, "remote", "add", "tmp_origin", info["origin"])
            _git(checkout, "fetch", "--quiet", "--no-tags", "--depth=1", "tmp_origin", info["c3"])
            pc._strip_all_refs_and_remotes(checkout)
            with self.assertRaisesRegex(pc.LeakageError, "post-review fix commit"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)

            # Standalone validate_zero_leakage also rejects unreferenced c3 when omitted from fix_commit_shas
            task_only_c4 = copy.deepcopy(task)
            task_only_c4["fix_commit_shas"] = [info["c4"]]
            with self.assertRaisesRegex(pc.LeakageError, "unallowed stored commit object"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task_only_c4)

    def test_validate_zero_leakage_fails_on_leaked_golden_text_and_fix_sha(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            checkout = pc.prepare_task_repo(
                task, tmp_path / "repos", repo_url_overrides={"example/synth": info["origin"]}
            )

            # 1. Line-wrapped golden comment leaked into workspace file
            leak_file = checkout / "NOTES.md"
            leak_file.write_text(
                "Review note:\nBuggyFeature subtracts one instead of\nadding one, producing an off-by-one return value across callers in feature.go.\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(pc.LeakageError, "leaked golden_comment"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)
            leak_file.unlink()

            # 2. Golden comment leaked into binary TreeDB data_dir segment
            data_dir = tmp_path / "treedb_data"
            data_dir.mkdir()
            vlog = data_dir / "value-0001.vlog"
            vlog.write_bytes(
                b"\x00\x01\x02"
                + b"BuggyFeature subtracts one instead of adding one, producing an off-by-one"
                + b"\x00\xff"
            )
            with self.assertRaisesRegex(pc.LeakageError, "data_dir"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task, data_dir=data_dir)
            vlog.unlink()

            # 3. Fix commit SHA leaked into data_dir
            meta = data_dir / "github_pr.json"
            meta.write_text(json.dumps({"fix": info["c3"]}), encoding="utf-8")
            with self.assertRaisesRegex(pc.LeakageError, "fix_commit_sha"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task, data_dir=data_dir)

            # 4. CLI --validate-zero-leakage returns non-zero on leakage
            manifest_path = tmp_path / "m.json"
            manifest_path.write_text(json.dumps({"tasks": [task]}), encoding="utf-8")
            rc = pc.main(
                [
                    "--validate-zero-leakage",
                    "--repo-dir",
                    str(checkout),
                    "--manifest",
                    str(manifest_path),
                    "--task-id",
                    task["task_id"],
                    "--data-dir",
                    str(data_dir),
                ]
            )
            self.assertEqual(rc, 1)

            # Removing leaked file makes CLI pass with rc=0
            meta.unlink()
            rc_ok = pc.main(
                [
                    "--validate-zero-leakage",
                    "--repo-dir",
                    str(checkout),
                    "--manifest",
                    str(manifest_path),
                    "--task-id",
                    task["task_id"],
                    "--data-dir",
                    str(data_dir),
                ]
            )
            self.assertEqual(rc_ok, 0)

    def test_validate_zero_leakage_fails_on_inverted_shas(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            clone = tmp_path / "clone"
            _git(tmp_path, "clone", "-q", info["origin"], str(clone))
            _git(clone, "checkout", "--quiet", "--detach", info["c1"])
            pc._strip_all_refs_and_remotes(clone)
            # base=c2, head=c1 -> head is ancestor of base (inverted)
            with self.assertRaisesRegex(pc.LeakageError, "inverted commit range"):
                pc.validate_zero_leakage(clone, info["c2"], info["c1"], {})

    def test_dirty_worktree_rejected_and_recreated_on_reuse(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            repos_dir = tmp_path / "repos"

            checkout = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
            )
            orig_content = (checkout / "feature.go").read_text(encoding="utf-8")
            self.assertIn("return n - 1", orig_content)

            # 1. Unstaged edit to tracked source file without changing HEAD
            (checkout / "feature.go").write_text(
                "package demo\nfunc BuggyFeature(n int) int { return n + 1 }\n",
                encoding="utf-8",
            )
            with self.assertRaisesRegex(pc.LeakageError, "dirty working tree or index"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)

            # 2. Staged edit also rejected
            _git(checkout, "add", "feature.go")
            with self.assertRaisesRegex(pc.LeakageError, "dirty working tree or index"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)

            # 3. Reuse path (force=False) rejects dirty checkout and recreates clean pre-fix tree
            recreated = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=False
            )
            self.assertEqual(recreated, checkout)
            self.assertEqual((recreated / "feature.go").read_text(encoding="utf-8"), orig_content)

            # 4. Untracked file also fails validation and is wiped on reuse
            (recreated / "scratch.txt").write_text("leftover trial output\n", encoding="utf-8")
            with self.assertRaisesRegex(pc.LeakageError, "dirty working tree or index"):
                pc.validate_zero_leakage(recreated, info["c1"], info["c2"], task)
            recreated2 = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=False
            )
            self.assertFalse((recreated2 / "scratch.txt").exists())

    def test_prepare_task_repo_rejects_inverted_commits_in_shallow_checkout(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            repos_dir = tmp_path / "repos"

            # Case A: Direct parent swapped (base=c2, head=c1)
            swapped_direct = self._sample_task(info)
            swapped_direct["task_id"] = "synth__swapped_direct"
            swapped_direct["base_sha"] = info["c2"]
            swapped_direct["head_sha"] = info["c1"]
            swapped_direct["memory_rules"] = []
            with self.assertRaisesRegex(pc.LeakageError, "inverted commit range"):
                pc.prepare_task_repo(
                    swapped_direct, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
                )
            self.assertFalse((repos_dir / "synth__swapped_direct").exists())

            # Case B: Multi-commit swap (base=c2, head=c0; 2 hops apart)
            swapped_multi = self._sample_task(info)
            swapped_multi["task_id"] = "synth__swapped_multi"
            swapped_multi["base_sha"] = info["c2"]
            swapped_multi["head_sha"] = info["c0"]
            swapped_multi["memory_rules"] = []
            with self.assertRaisesRegex(pc.LeakageError, "inverted commit range"):
                pc.prepare_task_repo(
                    swapped_multi, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
                )
            self.assertFalse((repos_dir / "synth__swapped_multi").exists())

            # Case C: Standalone validate_zero_leakage on depth-1 severed inverted checkout (c0 vs c2)
            severed = tmp_path / "severed_inverted"
            severed.mkdir()
            _git(severed, "init", "-q")
            _git(severed, "remote", "add", "origin", info["origin"])
            _git(severed, "fetch", "--quiet", "--no-tags", "--depth=1", "origin", info["c2"])
            _git(severed, "fetch", "--quiet", "--no-tags", "--depth=1", "origin", info["c0"])
            _git(severed, "checkout", "--quiet", "--detach", "--force", info["c0"])
            pc._strip_all_refs_and_remotes(severed)
            with self.assertRaisesRegex(pc.LeakageError, "unverifiable commit ordering|inverted commit range"):
                pc.validate_zero_leakage(severed, info["c2"], info["c0"], {})

    def test_memory_linked_commit_must_predate_base_sha(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            repos_dir = tmp_path / "repos"

            # 1. Exact Codex repro: rule linked to post-review commit c3 NOT listed in fix_commit_shas
            task_post_fix = self._sample_task(info)
            task_post_fix["task_id"] = "synth__linked_c3"
            task_post_fix["fix_commit_shas"] = [info["c4"]]
            task_post_fix["memory_rules"][0]["linked_commit_sha"] = info["c3"]
            with self.assertRaisesRegex(pc.LeakageError, "not a verified ancestor of base_sha"):
                pc.prepare_task_repo(
                    task_post_fix, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
                )
            self.assertFalse((repos_dir / "synth__linked_c3").exists())

            # 2. Rule linked to unrelated post-base squash commit c4 NOT listed in fix_commit_shas
            task_post_main = self._sample_task(info)
            task_post_main["task_id"] = "synth__linked_c4"
            task_post_main["fix_commit_shas"] = []
            task_post_main["memory_rules"][0]["linked_commit_sha"] = info["c4"]
            with self.assertRaisesRegex(pc.LeakageError, "not a verified ancestor of base_sha"):
                pc.prepare_task_repo(
                    task_post_main, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
                )
            self.assertFalse((repos_dir / "synth__linked_c4").exists())

            # 3. Rule linked to head_sha (c2) is rejected
            task_head_link = self._sample_task(info)
            task_head_link["task_id"] = "synth__linked_head"
            task_head_link["memory_rules"][0]["linked_commit_sha"] = info["c2"]
            with self.assertRaisesRegex(pc.LeakageError, "cannot equal head_sha"):
                pc.prepare_task_repo(
                    task_head_link, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
                )
            self.assertFalse((repos_dir / "synth__linked_head").exists())

            # 4. Standalone validate_zero_leakage rejects manually fetched c3 in .git/objects
            valid_task = self._sample_task(info)
            checkout = pc.prepare_task_repo(
                valid_task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
            )
            _git(checkout, "remote", "add", "tmp_origin", info["origin"])
            _git(checkout, "fetch", "--quiet", "--no-tags", "--depth=1", "tmp_origin", info["c3"])
            pc._strip_all_refs_and_remotes(checkout)
            tampered_task = copy.deepcopy(valid_task)
            tampered_task["fix_commit_shas"] = []
            tampered_task["memory_rules"][0]["linked_commit_sha"] = info["c3"]
            with self.assertRaisesRegex(pc.LeakageError, "not a verified ancestor of base_sha"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], tampered_task)

            # 5. Standalone validate_zero_leakage fails closed when shallow history severs ancestry
            #    between an older commit and base_sha (2 hops: c0 -> c1 -> c2, using base=c2, head=c3, linked=c0)
            severed = tmp_path / "severed_linked"
            severed.mkdir()
            _git(severed, "init", "-q")
            _git(severed, "remote", "add", "origin", info["origin"])
            _git(severed, "fetch", "--quiet", "--no-tags", "--depth=1", "origin", info["c0"])
            _git(severed, "fetch", "--quiet", "--no-tags", "--depth=1", "origin", info["c2"])
            _git(severed, "fetch", "--quiet", "--no-tags", "--depth=1", "origin", info["c3"])
            _git(severed, "checkout", "--quiet", "--detach", "--force", info["c3"])
            pc._strip_all_refs_and_remotes(severed)
            severed_task = {
                "memory_rules": [
                    {
                        "rule_id": "r_severed",
                        "linked_commit_sha": info["c0"],
                    }
                ]
            }
            with self.assertRaisesRegex(pc.LeakageError, "not a verified ancestor of base_sha"):
                pc.validate_zero_leakage(severed, info["c2"], info["c3"], severed_task)

    def test_hardening_checks_reflog_toplevel_ignored_traversal_and_compressed_data_dir(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)
            info = _create_synthetic_origin(tmp_path)
            task = self._sample_task(info)
            repos_dir = tmp_path / "repos"

            checkout = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}
            )

            # 1. Subdirectory of a git repo must be rejected by --show-toplevel check
            subdir = checkout / "sub"
            subdir.mkdir()
            with self.assertRaisesRegex(pc.LeakageError, "git worktree root"):
                pc.validate_zero_leakage(subdir, info["c1"], info["c2"], task)
            subdir.rmdir()

            # 2. Ignored generated artifact must fail cleanliness check and be wiped on reuse
            (checkout / ".gitignore").write_text("*.generated\n", encoding="utf-8")
            _git(checkout, "add", ".gitignore")
            # Test clean ignored artifact by committing nothing: instead use .git/info/exclude
            _git(checkout, "reset", "--hard", "-q", info["c2"])
            (checkout / ".git" / "info" / "exclude").write_text("*.generated\n", encoding="utf-8")
            (checkout / "trial.generated").write_text("leftover build output\n", encoding="utf-8")
            with self.assertRaisesRegex(pc.LeakageError, "dirty working tree or index"):
                pc.validate_zero_leakage(checkout, info["c1"], info["c2"], task)
            recreated = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=False
            )
            self.assertFalse((recreated / "trial.generated").exists())

            # 3. Detached HEAD reflog commit left behind after switching back to head_sha is caught
            (recreated / "feature.go").write_text(
                "package demo\nfunc BuggyFeature(n int) int { return n + 2 }\n", encoding="utf-8"
            )
            _git(recreated, "add", "feature.go")
            _git(recreated, "commit", "-q", "-m", "trial stray commit")
            _git(recreated, "checkout", "--quiet", "--detach", info["c2"])
            task_no_fixes = copy.deepcopy(task)
            task_no_fixes["fix_commit_shas"] = []
            with self.assertRaisesRegex(pc.LeakageError, "reflog|descendant|unrelated"):
                pc.validate_zero_leakage(recreated, info["c1"], info["c2"], task_no_fixes)

            # Recreate clean checkout for remaining assertions
            clean_co = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=True
            )

            # 4. Missing or non-directory --data-dir fails closed
            with self.assertRaisesRegex(pc.LeakageError, "does not exist or is not a directory"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=tmp_path / "missing_data_dir"
                )
            not_a_dir = tmp_path / "regular_file.txt"
            not_a_dir.write_text("hi\n", encoding="utf-8")
            with self.assertRaisesRegex(pc.LeakageError, "does not exist or is not a directory"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=not_a_dir)

            # 5. Gzip-compressed leak in data_dir is detected transparently
            gz_dir = tmp_path / "gz_data"
            gz_dir.mkdir()
            with gzip.open(gz_dir / "dump.txt.gz", "wb") as gz:
                gz.write(
                    b"BuggyFeature subtracts one instead of\nadding one, producing an off-by-one return value across callers in feature.go.\n"
                )
            with self.assertRaisesRegex(pc.LeakageError, "leaked golden_comment"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=gz_dir)

            # 6. Zstd / opaque TreeDB data_dir fails closed without treedb_bin, and verifies ALL collections via db export-jsonl
            zst_dir = tmp_path / "zst_data"
            zst_dir.mkdir()
            (zst_dir / "value-0001.log").write_bytes(b"\x28\xb5\x2f\xfd\x00\x58\x00\x00opaque")
            with self.assertRaisesRegex(pc.LeakageError, "compressed or opaque TreeDB"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=zst_dir)

            # 6a. Clean export containing an ordinary shared identifier ("BuggyFeature") must PASS (no OR false positive)
            mock_ok = tmp_path / "mock_treedb_ok.py"
            mock_ok.write_text(
                "#!/usr/bin/env python3\n"
                "import json\n"
                "print(json.dumps({'type': 'header', 'version': 1}))\n"
                "print(json.dumps({'collection': 'repo_chunks', 'doc': {'text': 'func BuggyFeature(n int) int { return n - 1 }'}}))\n"
                "print(json.dumps({'collection': 'agent_memories', 'doc': {'title': 'StableInvariant', 'body': 'Keep StableInvariant constant.'}}))\n",
                encoding="utf-8",
            )
            mock_ok.chmod(mock_ok.stat().st_mode | stat.S_IXUSR)
            res_ok = pc.validate_zero_leakage(
                clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_ok
            )
            self.assertTrue(res_ok["ok"])

            # 6b. Leaked golden prose inside compressed agent_memories (with JSON-escaped newline) MUST fail closed
            mock_mem_leak = tmp_path / "mock_treedb_mem_leak.py"
            mock_mem_leak.write_text(
                "#!/usr/bin/env python3\n"
                "import json\n"
                "print(json.dumps({'type': 'header', 'version': 1}))\n"
                "print(json.dumps({'collection': 'agent_memories', 'doc': {'body': 'BuggyFeature subtracts one instead of\\nadding one, producing an off-by-one return value across callers in feature.go.'}}))\n",
                encoding="utf-8",
            )
            mock_mem_leak.chmod(mock_mem_leak.stat().st_mode | stat.S_IXUSR)
            with self.assertRaisesRegex(pc.LeakageError, "agent_memories"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_mem_leak
                )

            # 6c. Empty, bare {}, or header-only output from exit-0 treedb_bin fails closed
            mock_empty = tmp_path / "mock_treedb_empty.py"
            mock_empty.write_text("#!/usr/bin/env python3\n", encoding="utf-8")
            mock_empty.chmod(mock_empty.stat().st_mode | stat.S_IXUSR)
            with self.assertRaisesRegex(pc.LeakageError, "incomplete export"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_empty
                )

            mock_header_only = tmp_path / "mock_treedb_header_only.py"
            mock_header_only.write_text(
                "#!/usr/bin/env python3\nprint('{\"type\": \"header\", \"version\": 1}')\n",
                encoding="utf-8",
            )
            mock_header_only.chmod(mock_header_only.stat().st_mode | stat.S_IXUSR)
            with self.assertRaisesRegex(pc.LeakageError, "incomplete export"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_header_only
                )

            mock_brace = tmp_path / "mock_treedb_brace.py"
            mock_brace.write_text("#!/usr/bin/env python3\nprint('{}')\n", encoding="utf-8")
            mock_brace.chmod(mock_brace.stat().st_mode | stat.S_IXUSR)
            with self.assertRaisesRegex(pc.LeakageError, "unrecognized record"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_brace
                )

            # 6d. Stray non-TreeDB .zst file fails closed even inside a detected TreeDB DB root
            (zst_dir / "sidecar.zst").write_bytes(b"\x28\xb5\x2f\xfd\x00\x00")
            with self.assertRaisesRegex(pc.LeakageError, "non-TreeDB compressed/opaque"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=zst_dir, treedb_bin=mock_ok
                )
            (zst_dir / "sidecar.zst").unlink()

            stray_zst_dir = tmp_path / "stray_zst_data"
            stray_zst_dir.mkdir()
            (stray_zst_dir / "random.zst").write_bytes(b"\x28\xb5\x2f\xfd\x00\x00")
            with self.assertRaisesRegex(pc.LeakageError, "non-TreeDB compressed/opaque"):
                pc.validate_zero_leakage(
                    clean_co, info["c1"], info["c2"], task, data_dir=stray_zst_dir, treedb_bin=mock_ok
                )

            # 6e. Linked git worktree sharing another object store is rejected on reuse
            wt_repos_dir = tmp_path / "wt_repos"
            wt_repos_dir.mkdir()
            wt_target = wt_repos_dir / task["task_id"]
            _git(Path(info["origin"]), "worktree", "add", "-q", "--detach", str(wt_target), info["c2"])
            self.assertTrue((wt_target / ".git").is_file())
            with self.assertRaisesRegex(pc.LeakageError, "isolated \\.git directory"):
                pc._verify_isolated_checkout_for_reuse(wt_target, info["c1"], info["c2"], task)
            _git(Path(info["origin"]), "worktree", "remove", "--force", str(wt_target))

            # 6f. Git object alternates in .git/objects/info/alternates rejected on reuse
            alt_file = clean_co / ".git" / "objects" / "info" / "alternates"
            alt_file.parent.mkdir(parents=True, exist_ok=True)
            alt_file.write_text(str(Path(info["origin"]) / ".git" / "objects") + "\n", encoding="utf-8")
            with self.assertRaisesRegex(pc.LeakageError, "git object alternates"):
                pc._verify_isolated_checkout_for_reuse(clean_co, info["c1"], info["c2"], task)
            alt_file.unlink()

            # 6g. Symlinked directory, symlinked file, or symlinked data_dir rejected fail-closed
            shared_db = tmp_path / "shared_db"
            shared_db.mkdir()
            (shared_db / "review.json").write_text(
                json.dumps({"comment": task["golden_comments"][0]["comment"]}), encoding="utf-8"
            )
            sym_data_dir = tmp_path / "sym_data_dir"
            sym_data_dir.mkdir()
            os.symlink(shared_db, sym_data_dir / "linked_db")
            with self.assertRaisesRegex(pc.LeakageError, "symlink not permitted"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=sym_data_dir)
            (sym_data_dir / "linked_db").unlink()

            os.symlink(shared_db / "review.json", sym_data_dir / "linked_file.json")
            with self.assertRaisesRegex(pc.LeakageError, "symlink not permitted"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=sym_data_dir)
            (sym_data_dir / "linked_file.json").unlink()

            sym_root = tmp_path / "sym_root_data_dir"
            os.symlink(shared_db, sym_root)
            with self.assertRaisesRegex(pc.LeakageError, "symlink not permitted"):
                pc.validate_zero_leakage(clean_co, info["c1"], info["c2"], task, data_dir=sym_root)
            sym_root.unlink()

            # 7. Reuse rejects checkouts with leftover refs/remotes or unreferenced loose commits in .git/objects
            _git(clean_co, "branch", "stray-at-head", info["c2"])
            _git(clean_co, "remote", "add", "stray_origin", info["origin"])
            recreated_iso = pc.prepare_task_repo(
                task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=False
            )
            self.assertEqual(_git(recreated_iso, "for-each-ref"), "")
            self.assertEqual(_git(recreated_iso, "remote"), "")

            # Create an unlisted stray commit, return to head_sha, expire reflog so commit is only in .git/objects
            (recreated_iso / "feature.go").write_text("package demo\n// stray loose object\n", encoding="utf-8")
            _git(recreated_iso, "add", "feature.go")
            _git(recreated_iso, "commit", "-q", "-m", "stray loose commit")
            stray_sha = _git(recreated_iso, "rev-parse", "HEAD")
            _git(recreated_iso, "checkout", "--quiet", "--detach", info["c2"])
            pc._strip_all_refs_and_remotes(recreated_iso)
            self.assertTrue(pc._git_commit_exists(recreated_iso, stray_sha))
            recreated_obj = pc.prepare_task_repo(
                task_no_fixes, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=False
            )
            self.assertFalse(pc._git_commit_exists(recreated_obj, stray_sha))

            # 8. Path traversal task_id is rejected before any filesystem mutation
            victim = tmp_path / "victim_dir"
            victim.mkdir()
            (victim / "keep.txt").write_text("important\n", encoding="utf-8")
            for bad_id in ("../victim_dir", "/tmp/abs_escape", "a/b", "..", "."):
                bad_task = copy.deepcopy(task)
                bad_task["task_id"] = bad_id
                with self.assertRaisesRegex(pc.CorpusError, "unsafe task_id"):
                    pc.prepare_task_repo(
                        bad_task, repos_dir, repo_url_overrides={"example/synth": info["origin"]}, force=True
                    )
            self.assertTrue((victim / "keep.txt").is_file())

    def test_streaming_normalized_scan_and_non_utf8_commit_header_and_pr_fallback_pin(self) -> None:
        with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp:
            tmp_path = Path(tmp)

            # 1. Streaming whitespace-normalized match across chunk boundaries (small chunk_size)
            big_txt = tmp_path / "wrapped.txt"
            padding = ("alpha beta gamma " * 40) + "\n"
            wrapped_leak = "BuggyFeature   subtracts\n\tone instead\nof adding one, producing an off-by-one"
            big_txt.write_text(padding + wrapped_leak + "\n" + padding, encoding="utf-8")
            needles_text = [
                ("golden_comment[0]", "BuggyFeature subtracts one instead of adding one, producing an off-by-one")
            ]
            hit, _ = pc._scan_file_for_needles(big_txt, [], needles_text, chunk_size=96)
            self.assertIsNotNone(hit)
            assert hit is not None
            self.assertEqual(hit[0], "golden_comment[0]")

            # 1b. Split multi-byte UTF-8 NBSP (\xc2\xa0) BETWEEN words across chunk boundary is preserved
            nbsp_txt = tmp_path / "split_nbsp.txt"
            # len(b"a"*51 + b"BuggyFeature") == 63 -> \xc2 lands at byte 63 (chunk 1) and \xa0 at byte 64 (chunk 2)
            nbsp_payload = (
                b"a" * 51
                + b"BuggyFeature\xc2\xa0subtracts one instead of adding one, producing an off-by-one"
            )
            self.assertEqual(nbsp_payload[63:65], b"\xc2\xa0")
            nbsp_txt.write_bytes(nbsp_payload)
            hit_nbsp, _ = pc._scan_file_for_needles(nbsp_txt, [], needles_text, chunk_size=64)
            self.assertIsNotNone(hit_nbsp)
            assert hit_nbsp is not None
            self.assertEqual(hit_nbsp[0], "golden_comment[0]")

            # 1c. JSON-escaped quotes/newlines/tabs in .json file are caught across every boundary offset
            quoted_comment = 'BuggyFeature uses "n - 1" instead of\n"n + 1"\tacross callers in feature.go.'
            quoted_needles = [("golden_comment[0]", pc._normalize_ws(quoted_comment))]
            encoded_body = json.dumps(quoted_comment)[1:-1]  # contains \" and \n and \t
            first_bs = encoded_body.index('\\"')
            for cut_offset in (64 - 5, 64 - 1, 64 - 6):
                pad_len = cut_offset - first_bs
                self.assertGreater(pad_len, 0)
                json_leak = tmp_path / f"leaked_review_{cut_offset}.json"
                raw_json = ("x" * pad_len) + encoded_body + " trailing"
                self.assertEqual(raw_json[cut_offset : cut_offset + 2], '\\"')
                json_leak.write_text(raw_json, encoding="utf-8")
                hit_json, _ = pc._scan_file_for_needles(json_leak, [], quoted_needles, chunk_size=64)
                self.assertIsNotNone(hit_json, f"missed JSON escape at cut_offset={cut_offset}")
                assert hit_json is not None
                self.assertEqual(hit_json[0], "golden_comment[0]")

            # Split \u0022 escape across chunk boundary is also decoded intact
            uni_body = encoded_body.replace('\\"', "\\u0022")
            first_u = uni_body.index("\\u0022")
            uni_leak = tmp_path / "leaked_review_unicode.json"
            uni_raw = ("x" * (64 - 3 - first_u)) + uni_body
            self.assertEqual(uni_raw[61:67], "\\u0022")
            uni_leak.write_text(uni_raw, encoding="utf-8")
            hit_uni, _ = pc._scan_file_for_needles(uni_leak, [], quoted_needles, chunk_size=64)
            self.assertIsNotNone(hit_uni)
            assert hit_uni is not None
            self.assertEqual(hit_uni[0], "golden_comment[0]")

            # 2. _verify_no_unallowed_stored_commits raises LeakageError (not CorpusError) on rev-list failure
            with tempfile.TemporaryDirectory(prefix="treedb_code_review_prep_test_") as tmp2:
                tmp2_path = Path(tmp2)
                info2 = _create_synthetic_origin(tmp2_path)
                t2 = self._sample_task(info2)
                co2 = pc.prepare_task_repo(
                    t2, tmp2_path / "repos", repo_url_overrides={"example/synth": info2["origin"]}
                )
                orig_git_fn = pc._git

                def _fail_rev_list(repo_dir: Path, *args: str, check: bool = True):
                    if args and args[0] == "rev-list" and any(a.startswith("^") for a in args):
                        return subprocess.CompletedProcess(
                            ["git", *args], 128, "", "fatal: bad object missing-parent"
                        )
                    return orig_git_fn(repo_dir, *args, check=check)

                pc._git = _fail_rev_list  # type: ignore[assignment]
                try:
                    with self.assertRaisesRegex(pc.LeakageError, "failed checking stored commit ancestry"):
                        pc._verify_no_unallowed_stored_commits(co2, {info2["c1"], info2["c2"]})
                finally:
                    pc._git = orig_git_fn  # type: ignore[assignment]

            # 3. _resolve_pr_merge_base raises CorpusError on API failure or invalid merge_base SHA
            orig_gh_api = pc._gh_api_json
            try:
                def _fail_api(_ep: str):
                    raise pc.CorpusError("simulated gh api failure")

                pc._gh_api_json = _fail_api  # type: ignore[assignment]
                with self.assertRaisesRegex(pc.CorpusError, "failed resolving merge-base"):
                    pc._resolve_pr_merge_base("owner/repo", "a" * 40, "b" * 40)

                pc._gh_api_json = lambda _ep: {"merge_base_commit": {"sha": "not-a-sha"}}  # type: ignore[assignment]
                with self.assertRaisesRegex(pc.CorpusError, "invalid merge_base_commit.sha"):
                    pc._resolve_pr_merge_base("owner/repo", "a" * 40, "b" * 40)

                pc._gh_api_json = lambda _ep: {"merge_base_commit": {"sha": "c" * 40}}  # type: ignore[assignment]
                self.assertEqual(pc._resolve_pr_merge_base("owner/repo", "a" * 40, "b" * 40), "c" * 40)
            finally:
                pc._gh_api_json = orig_gh_api  # type: ignore[assignment]

            # 4. Non-UTF-8 (ISO-8859-1) commit message does not break _raw_commit_parents
            legacy_repo = tmp_path / "legacy_repo"
            legacy_repo.mkdir()
            _git(legacy_repo, "init", "-q", "-b", "main")
            (legacy_repo / "a.txt").write_text("v1\n", encoding="utf-8")
            _git(legacy_repo, "add", "a.txt")
            _git(legacy_repo, "commit", "-q", "-m", "initial")
            p1 = _git(legacy_repo, "rev-parse", "HEAD")

            (legacy_repo / "a.txt").write_text("v2\n", encoding="utf-8")
            _git(legacy_repo, "add", "a.txt")
            msg_file = tmp_path / "latin1_msg.txt"
            msg_file.write_bytes(b"fix caf\xe9 encoding\n")
            _git(legacy_repo, "-c", "i18n.commitEncoding=ISO-8859-1", "commit", "-q", "-F", str(msg_file))
            p2 = _git(legacy_repo, "rev-parse", "HEAD")
            self.assertEqual(pc._raw_commit_parents(legacy_repo, p2), [p1])

            # 3. PR ref fallback resolving to a different (newer) tip fails closed
            origin_pr = tmp_path / "origin_pr.git"
            origin_pr.mkdir()
            _git(origin_pr, "init", "-q", "-b", "main")
            _git(origin_pr, "config", "uploadpack.allowAnySHA1InWant", "true")
            (origin_pr / "f.go").write_text("package p\n", encoding="utf-8")
            _git(origin_pr, "add", "f.go")
            _git(origin_pr, "commit", "-q", "-m", "base")
            base = _git(origin_pr, "rev-parse", "HEAD")

            (origin_pr / "f.go").write_text("package p\n// buggy\n", encoding="utf-8")
            _git(origin_pr, "add", "f.go")
            _git(origin_pr, "commit", "-q", "-m", "pinned head")
            pinned_head = _git(origin_pr, "rev-parse", "HEAD")

            (origin_pr / "f.go").write_text("package p\n// fixed\n", encoding="utf-8")
            _git(origin_pr, "add", "f.go")
            _git(origin_pr, "commit", "-q", "-m", "newer moved PR tip")
            moved_tip = _git(origin_pr, "rev-parse", "HEAD")
            _git(origin_pr, "update-ref", "refs/pull/7/head", moved_tip)

            pr_task = {
                "task_id": "synth__moved_pr_tip",
                "repo": "example/pr",
                "lang": "go",
                "pr_number": 7,
                "pr_title": "Moved PR",
                "pr_url": "https://github.com/example/pr/pull/7",
                "base_sha": base,
                "head_sha": pinned_head,
                "is_clean": True,
                "golden_comments": [],
            }
            orig_git = pc._git

            def _reject_direct_head_fetch(repo_dir: Path, *args: str, check: bool = True):
                if len(args) >= 2 and args[0] == "fetch" and args[-1] == pinned_head:
                    return subprocess.CompletedProcess(
                        ["git", *args], 128, "", "error: Server does not allow request for unadvertised object"
                    )
                return orig_git(repo_dir, *args, check=check)

            pc._git = _reject_direct_head_fetch  # type: ignore[assignment]
            try:
                with self.assertRaisesRegex(pc.LeakageError, "PR ref fallback"):
                    pc.prepare_task_repo(
                        pr_task, tmp_path / "repos_pr", repo_url_overrides={"example/pr": str(origin_pr)}
                    )
            finally:
                pc._git = orig_git  # type: ignore[assignment]
            self.assertFalse((tmp_path / "repos_pr" / "synth__moved_pr_tip").exists())


if __name__ == "__main__":
    unittest.main()
