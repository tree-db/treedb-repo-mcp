import unittest

from sync import compare_assets, verify_native


class ReleaseSafety(unittest.TestCase):
    def test_missing_bridge_report_blocks_bundle(self):
        with self.assertRaisesRegex(ValueError, "native"):
            verify_native({}, {}, {}, "v0.0.1")

    def test_substituted_archive_blocks_upload(self):
        with self.assertRaisesRegex(ValueError, "asset conflict"):
            compare_assets({"binary": "qualified"}, {"binary": "substituted"})

    def test_retry_only_uploads_missing_assets(self):
        self.assertEqual(["sums"], compare_assets({"binary": "good", "sums": "sum"},
                                                {"binary": "good"}))
        self.assertEqual([], compare_assets({"binary": "good"}, {"binary": "good"}))


from unittest.mock import patch
import sync

A, B = "a"*40, "b"*40


class Authorization(unittest.TestCase):
    def test_exact_native_report(self):
        tag = "v0.1.2"
        name = f"treedb-repo-mcp_{tag}_darwin_arm64.tar.gz"
        assets = {name: "c"*64}
        identity = dict(sha=A, run_id=1, run_attempt=2)
        report = dict(candidate_sha=A, run_id=1, run_attempt=2, version=tag, archive=name,
                      archive_sha256=assets[name], target="darwin-arm64", tests=dict.fromkeys(sync.CHECKS, "pass"))
        digest = sync.sha256(sync.canonical(report))
        evidence = dict(native_smoke=report, native_smoke_sha256=digest)
        self.assertEqual(digest, verify_native(evidence, assets, identity, tag))
        for key, value in (("run_attempt", 1), ("version", "v0.1.1"), ("candidate_sha", B),
                           ("archive_sha256", "d"*64), ("tests", {})):
            wrong = dict(report, **{key:value})
            with self.assertRaises(ValueError):
                verify_native(dict(native_smoke=wrong, native_smoke_sha256=sync.sha256(sync.canonical(wrong))),
                              assets, identity, tag)
        with self.assertRaises(ValueError):
            verify_native(dict(evidence, native_smoke_sha256="d"*64), assets, identity, tag)

    def test_clearance_is_scoped_to_the_issue_and_commits(self):
        approval = dict(author_association="OWNER", issue_url=f"https://api.github.com/repos/{sync.REPO}/issues/556",
                        body=f"Clear MCP release hold #556 for packages/pi-treedb: {A}..{B}.")
        sync.check_clearance(A, B, True, approval)
        sync.check_clearance(A, B, False, None)
        for bad in (None, dict(approval, author_association="NONE"), dict(approval, issue_url="elsewhere"),
                    dict(approval, body="approved")):
            with self.assertRaises(ValueError):
                sync.check_clearance(A, B, True, bad)
        with self.assertRaises(ValueError):
            sync.check_clearance(B, A, True, approval)

    def test_missing_or_disabled_switch(self):
        for state in (None, {"value":"false"}):
            with patch.object(sync, "api", return_value=state), self.assertRaisesRegex(ValueError, "held"):
                sync.hold(A, None)

    def test_no_downgrade_or_prerelease(self):
        for tag in ("v0.1.0", "v0.2.0-rc.1"):
            with self.assertRaises(ValueError):
                sync.upstream_next(tag, "v0.1.1", {}, set())

    def test_tag_collision_before_dispatch(self):
        plan = {"request":{"module_versions":{"mcp":"v0.1.2"}}}
        with patch.object(sync, "prepared_authorization", return_value=({}, plan, A)), \
                patch.object(sync, "target", return_value=B), patch.object(sync, "release_run") as run:
            with self.assertRaisesRegex(ValueError, "another commit"):
                sync.stage(None)
            run.assert_not_called()

    def test_attempt_and_workflow_bound_to_main(self):
        repo = {"full_name":sync.REPO}
        run = dict(id=12, run_attempt=1, head_branch="main", head_sha=A, path=".github/workflows/sync-treedb.yml",
                   event="schedule", repository=repo, head_repository=repo)
        for field, value in (("run_attempt",2), ("head_branch","topic"), ("head_sha",B), ("event","push")):
            with self.assertRaises(ValueError):
                sync.match_run(dict(run, **{field:value}), sync.pin(12,1), "sync-treedb.yml", A, sync.SYNC_EVENTS)

    def test_daily_callback_replays_latest_verified_completion(self):
        completed = {"v0.1.10": {}, "v0.1.9": {}}
        self.assertEqual("v0.1.10", sync.callback_tag("", completed))
        self.assertEqual("v0.1.9", sync.callback_tag("v0.1.9", completed))
        self.assertIsNone(sync.callback_tag("v0.1.8", completed))
        self.assertIsNone(sync.callback_tag("", {}))

    def test_protection_allows_omitted_bypass_actors_and_rejects_wrong_actors(self):
        def rule(types, actors=None):
            item = {"target":"tag", "enforcement":"active",
                    "conditions":{"ref_name":{"include":["refs/tags/v*"], "exclude":[]}},
                    "rules":[{"type": t} for t in types]}
            if actors is not None:
                item["bypass_actors"] = actors
            return item
        writer = [{"actor_type":"Integration", "actor_id":10, "bypass_mode":"always"}]
        wrong = [{"actor_type":"Integration", "actor_id":99, "bypass_mode":"always"}]
        create = rule(["creation"], writer)
        fixed = rule(["update","deletion"], [])
        sync.protected([create, fixed], 10)
        sync.protected([rule(["creation"]), rule(["update","deletion"])], 10)
        for bad in ([create], [fixed], [rule(["creation", "update", "deletion"])],
                    [fixed, rule(["creation"], wrong)],
                    [rule(["creation"]), rule(["update","deletion"], wrong)],
                    [fixed, dict(create, enforcement="evaluate")]):
            with self.assertRaises(ValueError):
                sync.protected(bad, 10)

    def test_verifier_accepts_transition_contract_digests_and_rejects_unreviewed(self):
        import tempfile
        from pathlib import Path
        sample = b"def parse_json(b):\n    return {'ok': True}\n"
        sample_digest = sync.sha256(sample)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Both current and previous reviewed transition digests are accepted.
            for patch_attr in ("CONTRACT", "LEGACY_CONTRACTS"):
                val = sample_digest if patch_attr == "CONTRACT" else frozenset({sample_digest})
                with patch.object(sync, patch_attr, val), \
                        patch.object(sync, "command", side_effect=[sample, b'{"schema_version":1}']):
                    mod, pol, _ = sync.verifier(A, root)
                    self.assertEqual(pol, {"ok": True})
                    self.assertTrue(hasattr(mod, "parse_json"))
            # Unreviewed digests are rejected before writing or executing contract.py.
            unreviewed = root / "unreviewed"
            unreviewed.mkdir()
            with patch.object(sync, "command", return_value=b"raise RuntimeError('should not execute')\n"):
                with self.assertRaisesRegex(ValueError, "review and repin upstream contract"):
                    sync.verifier(A, unreviewed)
                self.assertFalse((unreviewed / "contract.py").exists())
