from dataclasses import asdict, replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, mock
import json
import os
import subprocess
import textwrap

import release_assets as release


NOW = datetime(2026, 12, 18, tzinfo=timezone.utc)
CURRENT = "65c4c391ef68-r100-1"
NEXT = "abcdef012345-r200-1"
DIGEST = release.digest(b"data")


def time_at(days):
    return (NOW + timedelta(days=days)).isoformat()


def archive(stem):
    return f"treedb-index-{stem}.tar.zst"


def manifest(stem, segment_count=0):
    row = {
        "format_version": 1,
        "pack_kind": "physical_treedb",
        "archive_name": archive(stem),
        "archive_bytes": 4,
        "archive_sha256": DIGEST,
    }
    if segment_count:
        row.update({
            "remote_index_archive_name": f"treedb-index-meta-{stem}.tar.zst",
            "remote_index_archive_bytes": 4,
            "remote_index_archive_sha256": DIGEST,
            "remote_segments": [
                {
                    "path": f"treedb/value_vlog/value-l0-{i:06}.log",
                    "asset_name": f"treedb-seg-{stem}-value_vlog-value-l0-{i:06}.log",
                    "bytes": 4,
                    "sha256": DIGEST,
                }
                for i in range(segment_count)
            ],
        })
    return row


class FakeGitHub:
    def __init__(self, inventory):
        self.assets = inventory.assets.copy()
        self.raw = inventory.manifest
        self.id = inventory.release_id
        self.pages = []
        self.deleted = []
        self.fail_delete_at = None

    def release(self):
        # Tag lookup provides an incomplete list. Only paged enumeration is authoritative.
        return {"id": self.id, "assets": []}

    def asset_page(self, release_id, page):
        assert release_id == self.id
        self.pages.append(page)
        items = list(self.assets.values())
        return [asdict(asset) for asset in items[(page - 1) * 100:page * 100]]

    def read_asset(self, asset):
        assert asset == self.assets[release.MANIFEST]
        return self.raw

    def delete(self, asset):
        if len(self.deleted) == self.fail_delete_at:
            raise subprocess.CalledProcessError(1, ["fake-delete", str(asset.id)])
        self.deleted.append(asset)
        del self.assets[asset.name]


class ReleaseAssetsTest(TestCase):
    def setUp(self):
        self.assets = {}
        self.current = self.generation(CURRENT, -10, 163)
        self.raw = json.dumps(self.current).encode()
        _, _, checksum = release.immutable_files(self.current, True)
        self.add(release.MANIFEST, -10, self.raw)
        self.add(release.CHECKSUM, -10, checksum)
        self.pack = manifest(NEXT, 145)

    def add(self, name, day, raw=b"data", spec=None):
        if spec is None:
            spec = release.FileSpec(len(raw), release.digest(raw))
        self.assets[name] = release.Asset(len(self.assets) + 1, name, spec.bytes, "uploaded",
                                          time_at(day), time_at(day), f"sha256:{spec.sha256}")

    def generation(self, stem, day, segments):
        row = manifest(stem, segments)
        _, files, _ = release.immutable_files(row, bool(segments))
        for name, spec in files.items():
            self.add(name, day, spec=spec)
        return row

    def near_capacity(self):
        for i in range(6):
            stem = f"{i:012x}-r{101 + i}-1"
            self.generation(stem, -12 if i < 2 else -7 if i < 5 else -1, 103)
            # Missing segment is indistinguishable from an untracked layout.
            # The early groups have no temporal proof, and the newest is in grace.
            self.assets.pop(f"treedb-seg-{stem}-value_vlog-value-l0-000000.log")
        while len(self.assets) < 998:
            self.add(f"unmanaged-{len(self.assets)}", -13)
        # Normalize fake identity after the removal steps.
        self.assets = {name: replace(asset, id=i) for i, (name, asset) in enumerate(self.assets.items(), 1)}

    def inventory(self):
        return release.Inventory(1, self.assets.copy(), self.raw)

    def plan(self, inventory=None, pins=(), reclaim=True, reserved=None):
        stem, files, checksum = release.immutable_files(self.pack, bool(self.pack.get("remote_segments")))
        return release.build_plan(inventory or self.inventory(), json.dumps(self.pack).encode(), stem,
                                  files, checksum, pins, reclaim, NOW, reserved)

    def test_near_capacity_prunes_only_expired_proven_orphans(self):
        self.near_capacity()
        fake = FakeGitHub(self.inventory())
        before = release.snapshot(fake)
        self.assertEqual(fake.pages, list(range(1, 12)))
        plan = self.plan(before)
        self.assertEqual(plan["existing_count"], 998)
        self.assertEqual(plan["unpruned_peak_count"], 1146)
        self.assertEqual(plan["count_after_prune_and_upload"], 936)
        self.assertEqual(len(plan["delete"]), 210)
        released_stems = {"000000000002-r103-1", "000000000003-r104-1"}
        for name in plan["delete"]:
            self.assertTrue(any(stem in name for stem in released_stems), name)
        release.prune(fake, before, plan)
        self.assertEqual(len(fake.assets), 788)
        self.assertEqual(fake.raw, self.raw)
        self.assertIn(archive(CURRENT), fake.assets)

    def test_pins_and_foreign_lookalike_protect_entire_generations(self):
        self.near_capacity()
        self.add("treedb-seg-000000000003-r104-1-foreign.log", -12)
        with self.assertRaisesRegex(release.UnsafeRelease, "no assets changed"):
            self.plan(pins=["000000000002-r103-1"])
        with self.assertRaisesRegex(release.UnsafeRelease, "no assets changed"):
            self.plan(reclaim=False)
        self.assertIn("treedb-seg-000000000003-r104-1-foreign.log", self.assets)

    def test_rollback_rename_cannot_create_an_orphan_proof(self):
        self.near_capacity()
        self.assets[release.MANIFEST] = replace(self.assets[release.MANIFEST], updated_at=time_at(-8))
        with self.assertRaisesRegex(release.UnsafeRelease, "no assets changed"):
            self.plan()

    def test_active_manifest_and_prune_failures_stop_before_upload(self):
        self.near_capacity()
        before = self.inventory()
        plan = self.plan(before)
        fake = FakeGitHub(before)
        fake.raw += b" "
        with self.assertRaisesRegex(release.UnsafeRelease, "before writes"):
            release.prune(fake, before, plan)
        self.assertEqual(fake.deleted, [])

        fake = FakeGitHub(before)
        fake.fail_delete_at = 1
        with self.assertRaises(subprocess.CalledProcessError):
            release.prune(fake, before, plan)
        self.assertEqual(len(fake.deleted), 1)
        self.assertIn(archive(CURRENT), fake.assets)

        fake = FakeGitHub(before)
        delete = fake.delete

        def delete_and_flip(asset):
            delete(asset)
            fake.raw = b"moved while pruning"

        fake.delete = delete_and_flip
        with self.assertRaisesRegex(release.UnsafeRelease, "while pruning"):
            release.prune(fake, before, plan)

    def test_immutable_collisions_require_exact_digest_and_size(self):
        self.pack = self.generation(NEXT, -1, 0)
        self.assertEqual(self.plan()["upload"], [])
        self.assets[archive(NEXT)] = replace(self.assets[archive(NEXT)], digest=None)
        with self.assertRaisesRegex(release.UnsafeRelease, "collision cannot be verified"):
            self.plan()

    def test_live_remote_segment_missing_and_invalid_metadata_fail_closed(self):
        first = self.current["remote_segments"][0]["asset_name"]
        del self.assets[first]
        with self.assertRaisesRegex(release.UnsafeRelease, "live manifest asset missing"):
            self.plan()
        self.raw = b'{"archive_name":"a","archive_name":"b"}'
        with self.assertRaisesRegex(release.UnsafeRelease, "duplicate manifest key"):
            self.plan()

    def test_local_plan_disabled_remote_and_strict_asset_size(self):
        self.pack = manifest(NEXT)
        with TemporaryDirectory() as temporary:
            p = Path(temporary)
            (p / release.MANIFEST).write_text(json.dumps(self.pack))
            (p / archive(NEXT)).write_bytes(b"data")
            (p / release.CHECKSUM).write_text(f"{DIGEST}  {archive(NEXT)}\n")
            with self.assertRaisesRegex(release.UnsafeRelease, "invalid remote layout"):
                release.load_pack(p, remote=True)
            _, _, files, _ = release.load_pack(p, remote=False)
            self.assertEqual(set(files), {archive(NEXT), archive(NEXT) + ".sha256"})
            (p / archive(NEXT)).write_bytes(b"size differs")
            with self.assertRaisesRegex(release.UnsafeRelease, "size changed"):
                release.load_pack(p, remote=False)
            self.pack["archive_bytes"] = release.SIZE_LIMIT
            with self.assertRaisesRegex(release.UnsafeRelease, "strictly under 2 GiB"):
                self.plan()

    def test_reject_wrong_segment_flattening_and_duplicates(self):
        self.pack = manifest(NEXT, 1)
        seg = self.pack["remote_segments"][0]
        seg["asset_name"] = "opaque-asset"
        with self.assertRaisesRegex(release.UnsafeRelease, "unexpected remote asset"):
            self.plan()
        self.pack = manifest(NEXT, 1)
        self.pack["remote_segments"] *= 2
        with self.assertRaisesRegex(release.UnsafeRelease, "duplicate publication asset"):
            self.plan()

    def test_reject_duplicate_pages(self):
        fake = FakeGitHub(self.inventory())
        page_one = fake.asset_page(1, 1)
        with mock.patch.object(fake, "asset_page", return_value=page_one):
            with self.assertRaisesRegex(release.UnsafeRelease, "duplicate asset"):
                release.snapshot(fake)

    def test_first_publish_counts_both_public_metadata_assets(self):
        self.pack = manifest(NEXT)
        self.raw = None
        self.assets.clear()
        for i in range(998):
            self.add(f"foreign-{i}", -4)
        with self.assertRaisesRegex(release.UnsafeRelease, r"998 existing \+ 4 new"):
            self.plan()
        del self.assets["foreign-997"], self.assets["foreign-996"]
        self.assertEqual(self.plan()["peak_count"], 1000)
        with self.assertRaisesRegex(release.UnsafeRelease, r"996 existing \+ 5 new"):
            self.plan(reserved={"extra-rollback-metadata.json": 4})

    def test_action_preflights_capacity_then_uploads_in_order(self):
        root = Path(__file__).resolve().parents[1]
        action = (root / "action.yml").read_text()
        step = action.split("    - name: Publish pack / snapshot to GitHub Release", 1)[1]
        shell = textwrap.dedent(step.split("      run: |\n", 1)[1])
        with TemporaryDirectory() as temporary:
            pack = Path(temporary)
            fixture = manifest(NEXT)
            (pack / release.MANIFEST).write_text(json.dumps(fixture))
            (pack / archive(NEXT)).write_bytes(b"data")
            (pack / release.CHECKSUM).write_text(f"{DIGEST}  {archive(NEXT)}\n")
            trace = pack / "trace"
            gh = pack / "gh"
            gh.write_text(textwrap.dedent("""\
                #!/usr/bin/env python3
                from urllib.parse import parse_qs, urlsplit
                import json
                import os
                import sys

                with open(os.environ["TRACE"], "a") as log:
                    print(" ".join(sys.argv[1:]), file=log)
                args = sys.argv[1:]
                if args == ["release", "view", "ci-fixture"] or args[:2] == ["release", "upload"]:
                    sys.exit(0)
                if args[0] != "api" or len(args) != 2:
                    sys.exit(1)
                if "/tags/" in args[1]:
                    print('{"id":1}')
                    sys.exit(0)
                page = int(parse_qs(urlsplit(args[1]).query)["page"][0])
                print(json.dumps([
                    {"id": i + 1, "name": f"opaque-{i}", "size": 1, "state": "uploaded",
                     "created_at": "2025-01-01T00:00:00Z", "updated_at": "2025-01-01T00:00:00Z"}
                    for i in range((page - 1) * 100, min(page * 100, int(os.environ["FIXTURE_COUNT"])))
                ]))
            """))
            gh.chmod(0o755)
            env = dict(os.environ, PATH=f"{pack}{os.pathsep}{os.environ['PATH']}",
                       GH_REPO="fixture/repo", TAG="ci-fixture", PACK_FORMAT="physical",
                       MANIFEST=str(pack / release.MANIFEST), ARCHIVE=str(pack / archive(NEXT)),
                       CHECKSUM=str(pack / release.CHECKSUM), ACTION_PATH=str(root),
                       PUBLISH_REMOTE_RANGE="false", RECLAIM_EXPIRED_ORPHANS="false",
                       PROTECTED_GENERATIONS="", TRACE=str(trace), FIXTURE_COUNT="998")
            result = subprocess.run(["bash", "-c", shell], env=env, capture_output=True,
                                    text=True, timeout=30)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("998 existing + 4 new", result.stderr)
            calls = trace.read_text()
            self.assertIn("page=11", calls)
            self.assertNotIn("release upload", calls)
            self.assertNotIn("DELETE", calls)

            trace.unlink()
            env["FIXTURE_COUNT"] = "0"
            result = subprocess.run(["bash", "-c", shell], env=env, capture_output=True,
                                    text=True, timeout=30)
            self.assertEqual(result.returncode, 0, result.stderr)
            calls = trace.read_text().splitlines()
            uploads = [i for i, cmd in enumerate(calls) if cmd.startswith("release upload")]
            self.assertEqual(len(uploads), 3)
            self.assertEqual(sum("page=1" in call for call in calls[:uploads[0]]), 3)
            self.assertTrue(calls[uploads[0]].endswith(f"{pack / archive(NEXT)} {pack / archive(NEXT)}.sha256"))
            self.assertTrue(calls[uploads[1]].endswith(str(pack / release.MANIFEST)))
            self.assertTrue(calls[uploads[2]].endswith(str(pack / release.CHECKSUM)))
