from dataclasses import asdict, replace
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, mock
from urllib.error import HTTPError
import io
import json

import release_assets as release
from release_transport import GitHubTransport, RequestError
from test_release_assets import CURRENT, NEXT, NOW, archive, manifest, time_at


class GitHubFixture:
    def __init__(self):
        self.assets = {}
        self.contents = {}
        self.next_id = 1
        self.events = []
        self.fail_once = {}
        self.corrupt = None
        self.day = -1

    def release(self):
        return {"id": 1, "upload_url": "https://uploads.github.com/fixture{?name,label}"}

    def asset_page(self, release_id, page):
        assert release_id == 1
        assets = list(self.assets.values())
        return [asdict(asset) for asset in assets[(page - 1) * 100:page * 100]]

    def read_asset(self, asset, limit):
        assert self.assets[asset.name] == asset
        raw = self.contents[asset.name]
        assert len(raw) <= limit
        if asset.name == release.MANIFEST and self.fail_once.get("readback") and self.day == self.readback_day:
            if asset.id > self.before_readback:
                del self.fail_once["readback"]
                return b"readback-corruption"
        return raw

    def asset_digest(self, asset):
        return f"sha256:{release.digest(self.contents[asset.name])}"

    def verify_range(self, asset):
        assert asset.size > 0
        self.events.append(("range", asset.name))

    def put(self, name, raw, label=None):
        assert name not in self.assets, name
        stamp = time_at(self.day)
        asset = release.Asset(self.next_id, name, len(raw), "uploaded", stamp, stamp,
                              f"sha256:{release.digest(raw)}", label)
        self.next_id += 1
        self.assets[name] = asset
        self.contents[name] = raw
        return asdict(asset)

    def upload(self, url, name, size, body, label=None):
        assert url == self.release()["upload_url"]
        raw = body.read()
        assert size == len(raw)
        self.events.append(("upload", name))
        if name in self.fail_once:
            err, commit = self.fail_once.pop(name)
            if commit == "uploaded":
                self.put(name, raw, label)
            elif commit == "starter":
                self.put(name, b"", label)
                self.assets[name] = replace(self.assets[name], state="starter")
            raise err
        if name == self.corrupt:
            raw = b"!" + raw[1:]
        return self.put(name, raw, label)

    def delete(self, asset):
        assert self.assets[asset.name] == asset
        self.events.append(("delete", asset.name))
        del self.assets[asset.name]
        del self.contents[asset.name]

    def set_label(self, asset, label):
        assert self.assets[asset.name] == asset
        self.events.append(("label", asset.name))
        if asset.name + ":label" in self.fail_once:
            err, _ = self.fail_once.pop(asset.name + ":label")
            raise err
        self.assets[asset.name] = replace(asset, label=label, updated_at=time_at(self.day))
        return asdict(self.assets[asset.name])


class PublisherTest(TestCase):
    def setUp(self):
        self.api = GitHubFixture()
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dir = Path(temp.name)
        self.previous = self.pack(CURRENT)
        _, _, old_checksum = release.immutable_files(release.parse_manifest(self.previous), False)
        self.api.put(archive(CURRENT), b"data")
        self.api.put(release.CHECKSUM, old_checksum)
        self.api.put(release.MANIFEST, self.previous)
        self.candidate = self.pack(NEXT, 4)

    def pack(self, stem, segments=0):
        m = manifest(stem, segments)
        _, files, checksum = release.immutable_files(m, bool(segments))
        for name in files:
            if not name.endswith(".sha256"):
                (self.dir / name).write_bytes(b"data")
        (self.dir / release.CHECKSUM).write_bytes(checksum)
        return json.dumps(m).encode()

    def transaction(self, raw=None, pins=()):
        raw = raw or self.candidate
        m = release.parse_manifest(raw)
        stem, files, checksum = release.immutable_files(m, bool(m.get("remote_segments")))
        view = release.snapshot(self.api)
        txn = release.Transaction(self.api, view, stem, raw, checksum)
        plan = release.build_plan(view, raw, stem, files, checksum, pins, True, NOW,
                                  txn.reserved(), self.api.asset_digest)
        return txn, plan, files

    def publish(self, raw=None, pins=(), retain=3):
        txn, plan, files = self.transaction(raw, pins)
        txn.inventory = release.prune(self.api, txn.inventory, plan)
        txn.publish(self.dir, files, lambda: pins, retain)

    def assert_previous_readable(self):
        self.assertEqual(self.api.contents[release.MANIFEST], self.previous)
        self.assertEqual(self.api.contents[archive(CURRENT)], b"data")
        _, _, checksum = release.immutable_files(release.parse_manifest(self.previous), False)
        self.assertEqual(self.api.contents[release.CHECKSUM], checksum)

    def test_stages_remote_generation_and_rollback_before_public_commit(self):
        untouched = self.dir / "untouched"
        untouched.write_bytes(b"unchanged")
        (self.dir / (archive(NEXT) + ".sha256")).symlink_to(untouched)
        self.publish()
        self.assertEqual(untouched.read_bytes(), b"unchanged")
        events = self.api.events
        manifest_write = events.index(("upload", release.MANIFEST))
        checksum_write = events.index(("upload", release.CHECKSUM))
        rollback_write = events.index(("upload", release.rollback_name(NEXT)))
        seed_checksum = events.index(("upload", archive(CURRENT) + ".sha256"))
        self.assertLess(seed_checksum, rollback_write)
        self.assertLess(rollback_write, checksum_write)
        self.assertLess(checksum_write, manifest_write)
        self.assertIn(("range", f"treedb-seg-{NEXT}-value_vlog-value-l0-000000.log"), events[:rollback_write])
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)
        self.assertEqual(self.api.contents[archive(CURRENT)], b"data")
        self.assertEqual(self.api.assets[release.rollback_name(NEXT)].label, release.COMMITTED)
        self.api.events.clear()
        self.publish()
        self.assertFalse([event for event in self.api.events if event[0] != "range"])

    def test_interrupted_publication_boundaries_restore_or_preserve_old_pack(self):
        initial_assets = self.api.assets.copy()
        initial_contents = self.api.contents.copy()
        transaction_name = release.rollback_name(NEXT)
        names = [archive(NEXT), archive(NEXT) + ".sha256", f"treedb-index-meta-{NEXT}.tar.zst",
                 f"treedb-seg-{NEXT}-value_vlog-value-l0-000001.log", archive(CURRENT) + ".sha256",
                 transaction_name, release.CHECKSUM, release.MANIFEST]
        for failed in names:
            with self.subTest(failed=failed):
                self.api.assets = initial_assets.copy()
                self.api.contents = initial_contents.copy()
                self.api.fail_once[failed] = (RequestError("injected boundary", 400), None)
                with self.assertRaises((release.UnsafeRelease, RequestError)):
                    self.publish()
                self.assert_previous_readable()
                self.publish()
                self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)

    def test_readback_failure_rolls_back_and_commit_mark_can_be_resumed(self):
        self.api.fail_once["readback"] = True
        self.api.before_readback = self.api.next_id
        self.api.readback_day = self.api.day
        with self.assertRaisesRegex(release.UnsafeRelease, "prior metadata restored"):
            self.publish()
        self.assert_previous_readable()

        receipt = release.rollback_name(NEXT)
        self.api.fail_once[receipt + ":label"] = (RequestError("mark interrupted", 400), None)
        with self.assertRaises(RequestError):
            self.publish()
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)
        self.assertEqual(self.api.assets[receipt].label, release.STAGED)
        self.publish()
        self.assertEqual(self.api.assets[receipt].label, release.COMMITTED)

    def test_rerun_recovers_from_process_loss_during_manifest_replacement(self):
        self.api.fail_once[release.MANIFEST] = (KeyboardInterrupt(), None)
        with self.assertRaises(KeyboardInterrupt):
            self.publish()
        self.assertNotIn(release.MANIFEST, self.api.assets)
        self.assertIn(archive(CURRENT), self.api.assets)
        self.assertEqual(self.api.assets[release.rollback_name(NEXT)].label, release.STAGED)
        self.publish()
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)
        self.assertEqual(self.api.events.count(("upload", archive(NEXT))), 1)

    def test_committed_rerun_readback_failure_preserves_live_publication(self):
        self.publish()
        transaction, plan, files = self.transaction()
        transaction.inventory = release.prune(self.api, transaction.inventory, plan)
        before = self.api.assets.copy()
        read_asset = self.api.read_asset

        def fail_readback(asset, limit):
            if asset.name == release.CHECKSUM:
                reader.side_effect = read_asset
                raise RequestError("checksum readback", 503, 1)
            return read_asset(asset, limit)

        with mock.patch.object(self.api, "read_asset", side_effect=fail_readback) as reader:
            with self.assertRaisesRegex(release.UnsafeRelease, "current generation preserved"):
                transaction.publish(self.dir, files, tuple, 3)
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)
        self.assertEqual(self.api.assets, before)

    def test_secondary_rate_limit_ambiguous_success_and_empty_starter_converge(self):
        new_archive = archive(NEXT)
        sidecar = new_archive + ".sha256"
        meta = f"treedb-index-meta-{NEXT}.tar.zst"
        self.api.fail_once.update({
            new_archive: (RequestError("secondary throttle", 429, 1), None),
            sidecar: (RequestError("connection dropped after successful post", delay=1), "uploaded"),
            meta: (RequestError("upstream returned starter", 502, 1), "starter"),
        })
        self.publish()
        self.assertEqual(self.api.events.count(("upload", new_archive)), 2)
        self.assertEqual(self.api.events.count(("upload", sidecar)), 1)
        self.assertEqual(self.api.events.count(("delete", meta)), 1)
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)

    def test_rerun_repairs_a_starter_prior_checksum_using_the_live_alias(self):
        old_sidecar = archive(CURRENT) + ".sha256"
        self.api.fail_once[old_sidecar] = (RequestError("upload interrupted", 400), "starter")
        with self.assertRaises(RequestError):
            self.publish()
        self.assert_previous_readable()
        self.assertEqual(self.api.assets[old_sidecar].state, "starter")
        old_alias = self.api.contents[release.CHECKSUM]
        self.publish()
        self.assertEqual(self.api.contents[old_sidecar], old_alias)
        self.assertEqual(self.api.events.count(("delete", old_sidecar)), 1)
        self.assertEqual(self.api.contents[release.MANIFEST], self.candidate)

    def test_checksum_mismatch_and_stale_second_writer_never_change_manifest(self):
        sidecar = archive(NEXT) + ".sha256"
        self.api.corrupt = sidecar
        with self.assertRaisesRegex(release.UnsafeRelease, "upload did not verify"):
            self.publish()
        self.assert_previous_readable()
        self.api.corrupt = None
        with self.assertRaisesRegex(release.UnsafeRelease, "collision cannot be verified"):
            self.publish()
        self.api.delete(self.api.assets[sidecar])
        txn, plan, _ = self.transaction()
        self.publish()
        before = len(self.api.events)
        with self.assertRaisesRegex(release.UnsafeRelease, "before writes"):
            release.prune(self.api, txn.inventory, plan)
        self.assertEqual(len(self.api.events), before)

    def test_retires_with_grace_after_readback_and_preserves_pins(self):
        stems = [CURRENT, NEXT] + [f"{i:012x}-r{1000 + i}-1" for i in range(1, 5)]
        self.api.day = -14
        for i, stem in enumerate(stems[1:], 1):
            self.api.day = -14 + i
            # The oldest pack remains pinned even after its grace expires.
            self.publish(self.pack(stem), pins=(CURRENT,), retain=4)
        self.assertIn(archive(CURRENT), self.api.assets)
        self.assertNotIn(archive(NEXT), self.api.assets)
        for stem in stems[-4:]:
            self.assertIn(archive(stem), self.api.assets)
        recent = "defabcdefabc-r100-1"
        self.api.day = 0
        self.publish(self.pack(recent), pins=(CURRENT,), retain=4)
        self.assertIn(archive(stems[-1]), self.api.assets)

    def test_retirement_preserves_entire_generation_with_ambiguous_bytes(self):
        self.api.day = -10
        self.publish()
        archive_asset = self.api.assets[archive(CURRENT)]
        self.api.assets[archive(CURRENT)] = replace(archive_asset, digest="sha256:" + "f" * 64)
        for i in range(1, 5):
            self.api.day = -10 + i
            self.publish(self.pack(f"{i:012x}-r{1000 + i}-1"))
        self.assertIn(archive(CURRENT), self.api.assets)
        self.assertIn(archive(CURRENT) + ".sha256", self.api.assets)


class TransportTest(TestCase):
    def test_honors_server_retry_after_before_the_next_request(self):
        with mock.patch.dict("os.environ", {"GITHUB_API_URL": "https://api.github.com", "GH_TOKEN": "fixture"}):
            api = GitHubTransport("acme/fake", "fixture")
        responses = [
            HTTPError(f"{api.base}/fixture", 429, "rate limited", {"Retry-After": "17"}, io.BytesIO()),
            mock.MagicMock(),
        ]
        with mock.patch.object(api.opener, "open", side_effect=responses), mock.patch("release_transport.time.sleep") as pause:
            with self.assertRaises(RequestError):
                api.request(f"{api.base}/fixture", "first request")
            api.request(f"{api.base}/fixture", "next request")
        delay = pause.call_args.args[0]
        self.assertGreater(delay, 16.9)
        self.assertLessEqual(delay, 17)
