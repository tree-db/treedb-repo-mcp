#!/usr/bin/env python3
"""Plan physical TreeDB publication on a serialized GitHub release tag."""

from __future__ import annotations

import argparse
from collections import defaultdict
from dataclasses import asdict, dataclass
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import sys
from release_transport import GitHubTransport, RequestError

ASSET_LIMIT = 1000
SIZE_LIMIT = 2 << 30
MANIFEST_LIMIT = 32 << 20
READER_GRACE = timedelta(hours=48)
MANIFEST = "treedb-index-manifest.json"
CHECKSUM = "treedb-index.sha256"
ARCHIVE_RE = re.compile(r"treedb-index-((?:[0-9a-f]{1,12}|snapshot)(?:-[a-z0-9_-][a-z0-9_.-]{0,63})?)\.tar\.zst")
CI_STEM = r"[0-9a-f]{12}-r[1-9][0-9]*-[1-9][0-9]*"
CI_ARCHIVE = re.compile(rf"treedb-index-({CI_STEM})\.tar\.zst(?:\.sha256)?")
CI_META = re.compile(rf"treedb-index-meta-({CI_STEM})\.tar\.zst")
CI_ROLLBACK = re.compile(rf"treedb-index-rollback-({CI_STEM})\.json")
CI_SEGMENT = re.compile(
    rf"treedb-seg-({CI_STEM})-(?:(?:leaf_vlog|value_vlog)-value-l\d+-\d+\.log"
    r"|column_assets-[a-zA-Z0-9_.-]+\.tca)"
)
SHA256 = re.compile(r"[0-9a-f]{64}")


class UnsafeRelease(ValueError):
    pass


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def required_size(size, name):
    if type(size) is not int or not 0 <= size < SIZE_LIMIT:
        raise UnsafeRelease(f"{name}: expected nonnegative size strictly under 2 GiB, got {size!r}")
    return size


def required_digest(sha, name):
    if not isinstance(sha, str) or SHA256.fullmatch(sha) is None:
        raise UnsafeRelease(f"{name}: missing or invalid SHA-256")
    return sha


def parse_manifest(raw):
    def unique_object(pairs):
        obj = {}
        for key, value in pairs:
            if key in obj:
                raise UnsafeRelease(f"duplicate manifest key: {key}")
            obj[key] = value
        return obj

    value = json.loads(raw, object_pairs_hook=unique_object)
    if not isinstance(value, dict) or value.get("format_version") != 1 or value.get("pack_kind") != "physical_treedb":
        raise UnsafeRelease("unrecognized physical manifest format")
    return value


@dataclass(frozen=True)
class FileSpec:
    bytes: int
    sha256: str


def immutable_files(manifest, remote):
    archive = manifest["archive_name"]
    match = ARCHIVE_RE.fullmatch(archive)
    if not match or ".." in archive:
        raise UnsafeRelease(f"unrecognized physical archive name: {archive!r}")
    stem = match[1]
    files = {}

    def put(name, size, sha):
        if name in files:
            raise UnsafeRelease(f"duplicate publication asset: {name}")
        files[name] = FileSpec(required_size(size, name), required_digest(sha, name))

    archive_sha = manifest.get("archive_sha256")
    put(archive, manifest.get("archive_bytes"), archive_sha)
    expected_checksum = f"{archive_sha}  {archive}\n".encode()
    put(archive + ".sha256", len(expected_checksum), digest(expected_checksum))

    meta = manifest.get("remote_index_archive_name")
    segments = manifest.get("remote_segments") or []
    if not remote:
        if meta or segments:
            raise UnsafeRelease("remote manifest received while remote publication is disabled")
        return stem, files, expected_checksum
    if meta != f"treedb-index-meta-{stem}.tar.zst" or not isinstance(segments, list):
        raise UnsafeRelease("invalid remote layout metadata")
    put(meta, manifest.get("remote_index_archive_bytes"), manifest.get("remote_index_archive_sha256"))
    for seg in segments:
        path = seg["path"]
        parts = PurePosixPath(path).parts
        if (len(parts) < 3 or parts[0] != "treedb" or ".." in parts or
                "/".join(parts) != path or re.fullmatch(r"[a-zA-Z0-9_./-]+", path) is None or
                not (parts[1] == "column_assets" or
                     (parts[1] in ("leaf_vlog", "value_vlog") and path.endswith(".log")))):
            raise UnsafeRelease(f"invalid remote segment path: {path!r}")
        expected = f"treedb-seg-{stem}-" + "-".join(parts[1:])
        if seg["asset_name"] != expected:
            raise UnsafeRelease(f"unexpected remote asset for {path}: {seg['asset_name']!r}")
        put(expected, seg.get("bytes"), seg.get("sha256"))
    return stem, files, expected_checksum


@dataclass(frozen=True)
class Asset:
    id: int
    name: str
    size: int
    state: str
    created_at: str
    updated_at: str
    digest: str | None
    label: str | None = None

    @classmethod
    def parse(cls, a):
        asset = cls(a["id"], a["name"], a["size"], a["state"], a["created_at"], a["updated_at"], a.get("digest"), a.get("label"))
        if type(asset.id) is not int or asset.id <= 0 or type(asset.size) is not int or asset.size < 0:
            raise UnsafeRelease(f"invalid asset ID or size for {asset.name!r}")
        if not isinstance(asset.name, str) or not asset.name:
            raise UnsafeRelease("invalid release asset name")
        return asset


def needs_upload(asset):
    return asset is None or (asset.state, asset.size) == ("starter", 0)


@dataclass(frozen=True)
class Inventory:
    release_id: int
    assets: dict
    manifest: bytes | None
    upload_url: str = ""

    def fingerprint(self):
        return digest(json.dumps({
            "release_id": self.release_id,
            "upload_url": self.upload_url,
            "assets": [asdict(self.assets[name]) for name in sorted(self.assets)],
            "manifest_sha256": digest(self.manifest) if self.manifest is not None else None,
        }, sort_keys=True).encode())


def snapshot(api):
    release = api.release()
    release_id = release["id"]
    if type(release_id) is not int or release_id <= 0:
        raise UnsafeRelease("invalid release ID")
    assets = {}
    ids = set()
    # Visit the final empty page even when GitHub returns exactly 100 per page.
    # Inconsistent or repeated pages fail closed rather than undercount.
    for page in range(1, ASSET_LIMIT // 100 + 2):
        entries = api.asset_page(release_id, page)
        if not isinstance(entries, list) or len(entries) > 100:
            raise UnsafeRelease(f"invalid release asset page {page}")
        if not entries:
            break
        for entry in entries:
            asset = Asset.parse(entry)
            if asset.name in assets or asset.id in ids:
                raise UnsafeRelease(f"duplicate asset in release pagination: {asset.name}")
            assets[asset.name] = asset
            ids.add(asset.id)
        if len(assets) > ASSET_LIMIT:
            raise UnsafeRelease(f"release already exceeds {ASSET_LIMIT} assets")
    else:
        raise UnsafeRelease("asset pagination did not terminate")
    manifest_asset = assets.get(MANIFEST)
    raw = None
    if not needs_upload(manifest_asset):
        raw = api.read_asset(manifest_asset, MANIFEST_LIMIT)
    return Inventory(release_id, assets, raw, release.get("upload_url", ""))


def timestamp(value):
    parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if parsed.tzinfo is None:
        raise UnsafeRelease(f"asset timestamp has no timezone: {value!r}")
    return parsed


def expired_orphans(inventory, protected_stems, now):
    # The tag owner attests that this exact CI namespace uses a new manifest
    # asset ID at every promotion and rollback. Renames break that proof.
    current = inventory.assets[MANIFEST]
    if current.created_at != current.updated_at:
        return []
    since = timestamp(current.created_at)
    groups = defaultdict(list)
    ambiguous_stems = set()
    for asset in inventory.assets.values():
        match = CI_ARCHIVE.fullmatch(asset.name) or CI_META.fullmatch(asset.name) or CI_SEGMENT.fullmatch(asset.name)
        if not match and asset.label == STAGED:
            match = CI_ROLLBACK.fullmatch(asset.name)
        if match:
            groups[match[1]].append(asset)
        else:
            similar = re.match(rf"treedb-(?:index-(?:meta-)?|seg-)({CI_STEM})(?=[.-]|$)", asset.name)
            if similar:
                ambiguous_stems.add(similar[1])
    expired = []
    for stem, assets in groups.items():
        if stem in protected_stems or stem in ambiguous_stems:
            continue
        if all(since < timestamp(a.created_at) <= timestamp(a.updated_at) <= now - READER_GRACE
               for a in assets):
            expired.append(sorted(assets, key=lambda a: a.name))
    return sorted(expired, key=lambda group: min(a.created_at for a in group))


def build_plan(inventory, raw, stem, files, checksum, pins, reclaim, now, reserved=None, verify_asset=None):
    protected_stems = {stem, *pins}
    if inventory.manifest is not None:
        live = parse_manifest(inventory.manifest)
        active, references, _ = immutable_files(live, bool(live.get("remote_index_archive_name")))
        protected_stems.add(active)
        # Some historical publishers only exposed the convenience checksum.
        versioned_checksum = live["archive_name"] + ".sha256"
        for name, spec in references.items():
            asset = inventory.assets.get(name)
            if name == versioned_checksum and needs_upload(asset):
                name = CHECKSUM
                asset = inventory.assets.get(name)
            if not asset or asset.state != "uploaded" or asset.size != spec.bytes:
                raise UnsafeRelease(f"live manifest asset missing or incomplete: {name}")
            if (asset.digest or verify_asset is not None) and not matches_asset(asset, spec, verify_asset):
                raise UnsafeRelease(f"live manifest asset digest mismatch: {name}")

    upload = []
    for name, spec in files.items():
        asset = inventory.assets.get(name)
        if needs_upload(asset):
            upload.append(name)
        elif not matches_asset(asset, spec, verify_asset):
            raise UnsafeRelease(f"immutable asset collision cannot be verified: {name}")

    metadata = {MANIFEST: len(raw), CHECKSUM: len(checksum)}
    metadata.update(reserved or {})
    for name, size in metadata.items():
        required_size(size, name)
    upload_sizes = {name: files[name].bytes for name in upload}
    upload_sizes.update(metadata)
    additions = sum(name not in inventory.assets for name in upload_sizes)
    before = len(inventory.assets)
    deletions = []
    if reclaim and inventory.manifest is not None and before + additions > ASSET_LIMIT:
        for group in expired_orphans(inventory, protected_stems, now):
            deletions.extend(group)
            if before + additions - len(deletions) <= ASSET_LIMIT:
                break
    peak = before + additions - len(deletions)
    if peak > ASSET_LIMIT:
        raise UnsafeRelease(f"release capacity: {before} existing + {additions} new - "
                            f"{len(deletions)} proven reclaimable = {peak} peak, limit {ASSET_LIMIT}; "
                            "no assets changed")
    plan = {
        "inventory": inventory.fingerprint(),
        "generation": stem,
        "existing_count": before,
        "new_count": additions,
        "upload": upload,
        "delete": [a.name for a in deletions],
        "unpruned_peak_count": before + additions,
        "peak_count": max(before, peak),
        "count_after_prune_and_upload": peak,
        "upload_bytes": sum(upload_sizes.values()),
        "manifest_sha256": digest(raw),
        "reader_pins": sorted(pins),
    }
    plan["id"] = digest(json.dumps(plan, sort_keys=True).encode())
    return plan


def prune(api, inventory, plan):
    if snapshot(api) != inventory:
        raise UnsafeRelease("release inventory or live manifest changed before writes")
    if not plan["delete"]:
        return inventory
    remaining = inventory.assets.copy()
    for name in plan["delete"]:
        api.delete(remaining.pop(name))
    pruned = Inventory(inventory.release_id, remaining, inventory.manifest, inventory.upload_url)
    if snapshot(api) != pruned:
        raise UnsafeRelease("release inventory or live manifest changed while pruning")
    return pruned


def load_pack(directory, remote):
    with (directory / MANIFEST).open("rb") as manifest:
        raw = manifest.read(MANIFEST_LIMIT + 1)
    if len(raw) > MANIFEST_LIMIT:
        raise UnsafeRelease("local manifest exceeds size limit")
    stem, files, checksum = immutable_files(parse_manifest(raw), remote)
    with (directory / CHECKSUM).open("rb") as sidecar:
        if sidecar.read(len(checksum) + 1) != checksum:
            raise UnsafeRelease("local checksum sidecar does not match the manifest")
    for name, spec in files.items():
        if name.endswith(".tar.zst.sha256"):
            continue
        p = directory / name
        if p.is_symlink() or not p.is_file() or p.stat().st_size != spec.bytes:
            raise UnsafeRelease(f"local asset missing or size changed: {name}")
    return raw, stem, files, checksum


ROLLBACK_PREFIX = "treedb-index-rollback-"
ROLLBACK_LIMIT = MANIFEST_LIMIT * 2
STAGED = "treedb-rollback-v1-staged"
COMMITTED = "treedb-rollback-v1-committed"


def matches_asset(asset, spec, verify=None):
    if asset.state != "uploaded" or asset.size != spec.bytes:
        return False
    sha = asset.digest
    if not sha and verify is not None:
        sha = verify(asset)
    return sha == f"sha256:{spec.sha256}"


def spec_for(raw):
    return FileSpec(len(raw), digest(raw))


def rollback_name(stem):
    return ROLLBACK_PREFIX + stem + ".json"


def rollback_record(api, asset):
    if asset.label not in (STAGED, COMMITTED):
        raise UnsafeRelease(f"unrecognized rollback metadata: {asset.name}")
    raw = api.read_asset(asset, ROLLBACK_LIMIT)
    record = json.loads(raw)
    if record["version"] != 1 or rollback_name(record["generation"]) != asset.name:
        raise UnsafeRelease(f"invalid rollback metadata: {asset.name}")
    required_digest(record["manifest_sha256"], asset.name)
    return raw, record


class Transaction:
    def __init__(self, api, inventory, stem, manifest, checksum):
        self.api = api
        self.inventory = inventory
        self.stem = stem
        self.name = rollback_name(stem)
        self.manifest = manifest
        self.checksum = checksum
        previous = inventory.manifest
        prior_asset = inventory.assets.get(CHECKSUM)
        prior_checksum = None
        if not needs_upload(prior_asset):
            prior_checksum = api.read_asset(prior_asset, 64 << 10)
        receipt = inventory.assets.get(self.name)
        if not needs_upload(receipt):
            backup, record = rollback_record(api, receipt)
            if record["manifest_sha256"] != digest(manifest):
                raise UnsafeRelease(f"rollback record belongs to different publication bytes: {self.name}")
            if receipt.label == COMMITTED and previous != manifest:
                raise UnsafeRelease(f"committed generation is no longer current: {self.name}")
            self.previous = record["previous_manifest"].encode() if record["previous_manifest"] is not None else None
            self.previous_checksum = record["previous_checksum"].encode() if record["previous_checksum"] is not None else None
            if previous not in (None, self.previous, manifest) or prior_checksum not in (None, self.previous_checksum, checksum):
                raise UnsafeRelease(f"current metadata has moved since transaction {self.name}")
            self.backup = backup
        else:
            if previous is None and any(a.name.startswith(ROLLBACK_PREFIX) and a.name != self.name
                                        for a in inventory.assets.values()):
                raise UnsafeRelease("public manifest is missing; recover the staged publication before starting a new generation")
            self.previous = previous
            self.previous_checksum = prior_checksum
            self.backup = json.dumps({
                "version": 1,
                "generation": stem,
                "manifest_sha256": digest(manifest),
                "previous_manifest": previous.decode() if previous is not None else None,
                "previous_checksum": prior_checksum.decode() if prior_checksum is not None else None,
            }, sort_keys=True, ensure_ascii=False).encode()

        self.prior_sidecar = None
        if self.previous:
            old = parse_manifest(self.previous)
            sidecar = old["archive_name"] + ".sha256"
            if needs_upload(inventory.assets.get(sidecar)):
                _, _, prior_expected = immutable_files(old, bool(old.get("remote_index_archive_name")))
                if self.previous_checksum != prior_expected:
                    raise UnsafeRelease("prior generation requires a valid versioned checksum before promotion")
                self.prior_sidecar = sidecar

    def reserved(self):
        result = {self.name: len(self.backup)}
        if self.prior_sidecar:
            result[self.prior_sidecar] = len(self.previous_checksum)
        if len(self.backup) > ROLLBACK_LIMIT:
            raise UnsafeRelease("rollback metadata exceeds size limit")
        return result

    def check_inventory(self):
        latest = snapshot(self.api)
        if (latest.release_id, latest.upload_url, latest.assets) != (
                self.inventory.release_id, self.inventory.upload_url, self.assets):
            raise UnsafeRelease("release IDs or assets changed during publication")
        return latest

    def ensure(self, name, source, spec, label=None):
        for attempt in range(3):
            existing = self.assets.get(name)
            if existing is not None and needs_upload(existing):
                self.api.delete(existing)
                del self.assets[name]
                existing = None
            if existing:
                if not matches_asset(existing, spec, self.api.asset_digest):
                    raise UnsafeRelease(f"asset byte mismatch: {name}")
                return existing
            try:
                with source.open("rb") if isinstance(source, Path) else io.BytesIO(source) as body:
                    asset = Asset.parse(self.api.upload(self.inventory.upload_url, name, spec.bytes, body, label))
                if asset.name != name or not matches_asset(asset, spec, self.api.asset_digest):
                    raise UnsafeRelease(f"GitHub upload did not verify: {name}")
                self.assets[name] = asset
                return asset
            except RequestError as err:
                if err.delay is not None and err.delay > 120:
                    raise
                if err.delay is None and err.status != 422:
                    raise
                latest = snapshot(self.api)
                if latest.release_id != self.inventory.release_id or {
                    k: v for k, v in latest.assets.items() if k != name
                } != self.assets:
                    raise UnsafeRelease(f"release changed while reconciling {name}") from err
                found = latest.assets.get(name)
                if found:
                    self.assets[name] = found
                    if matches_asset(found, spec, self.api.asset_digest):
                        return found
                if attempt == 2 or (err.status == 422 and not found):
                    raise

    def replace(self, name, raw):
        prior = self.assets.get(name)
        spec = spec_for(raw) if raw is not None else None
        if prior and spec is not None and matches_asset(prior, spec, self.api.asset_digest):
            return
        if prior:
            self.api.delete(prior)
            del self.assets[name]
        if raw is not None:
            self.ensure(name, raw, spec)

    def restore(self):
        state = snapshot(self.api)
        if state.release_id != self.inventory.release_id or state.manifest not in (None, self.manifest, self.previous):
            raise UnsafeRelease("public manifest changed during promotion; rollback is unsafe")
        alias = state.assets.get(CHECKSUM)
        if not needs_upload(alias):
            raw = self.api.read_asset(alias, 64 << 10)
            if raw not in (self.checksum, self.previous_checksum):
                raise UnsafeRelease("public checksum changed during promotion; rollback is unsafe")
        self.assets = state.assets.copy()
        self.replace(CHECKSUM, self.previous_checksum)
        self.replace(MANIFEST, self.previous)
        restored = self.check_inventory()
        if restored.manifest != self.previous:
            raise UnsafeRelease("restored manifest did not match the rollback copy")

    def publish(self, directory, files, read_pins, retain):
        self.assets = self.inventory.assets.copy()
        checked_range_classes = set()
        for name, spec in files.items():
            source = self.checksum if name.endswith(".tar.zst.sha256") else directory / name
            asset = self.ensure(name, source, spec)
            if name.startswith("treedb-seg-") and spec.bytes:
                prefix = f"treedb-seg-{self.stem}-"
                range_class = name.removeprefix(prefix).split("-", 1)[0]
                if range_class not in checked_range_classes:
                    self.api.verify_range(asset)
                    checked_range_classes.add(range_class)

        if self.prior_sidecar:
            self.ensure(self.prior_sidecar, self.previous_checksum, spec_for(self.previous_checksum))
        receipt = self.ensure(self.name, self.backup, spec_for(self.backup), STAGED)
        before = self.check_inventory()
        if before.manifest not in (None, self.previous, self.manifest):
            raise UnsafeRelease("public manifest changed before promotion")
        try:
            self.replace(CHECKSUM, self.checksum)
            self.replace(MANIFEST, self.manifest)
            after = self.check_inventory()
            if after.manifest != self.manifest or self.api.read_asset(after.assets[CHECKSUM], 64 << 10) != self.checksum:
                raise UnsafeRelease("public metadata did not match the promoted generation")
        except (ValueError, OSError, RequestError) as err:
            if before.manifest == self.manifest:
                raise UnsafeRelease(f"promotion readback failed; current generation preserved: {err}") from err
            try:
                self.restore()
            except (ValueError, OSError, RequestError) as rollback_err:
                raise UnsafeRelease(f"promotion failed ({err}); rollback failed ({rollback_err}); "
                                    f"recover using {self.name}") from rollback_err
            raise UnsafeRelease(f"promotion failed; prior metadata restored: {err}") from err

        if receipt.label == STAGED:
            committed = Asset.parse(self.api.set_label(receipt, COMMITTED))
            if committed.id != receipt.id or committed.name != receipt.name or committed.label != COMMITTED:
                raise UnsafeRelease("wrong asset changed while committing rollback record")
            self.assets[self.name] = committed
        elif receipt.label != COMMITTED:
            raise UnsafeRelease(f"unexpected rollback state: {receipt.label!r}")
        self.retire(read_pins, retain)

    def retire(self, read_pins, retain):
        # Only committed rollback records prove a generation was previously
        # live and when its last retirement started. Legacy history is retained.
        newest = {}
        backups = []
        for receipt in self.assets.values():
            if receipt.label != COMMITTED or not receipt.name.startswith(ROLLBACK_PREFIX):
                continue
            _, record = rollback_record(self.api, receipt)
            previous = record["previous_manifest"]
            retired_at = timestamp(receipt.updated_at)
            if previous is None:
                backups.append((receipt, record["generation"], retired_at, {}))
                continue
            previous_manifest = parse_manifest(previous.encode())
            stem, refs, _ = immutable_files(previous_manifest, bool(previous_manifest.get("remote_index_archive_name")))
            backups.append((receipt, record["generation"], retired_at, refs))
            if stem not in newest or retired_at > newest[stem][0]:
                newest[stem] = retired_at, refs

        active = parse_manifest(self.manifest)["archive_name"]
        cutoff = datetime.now(timezone.utc) - READER_GRACE
        if not any(retired_at <= cutoff for _, _, retired_at, _ in backups):
            return
        if self.check_inventory().manifest != self.manifest:
            raise UnsafeRelease("manifest changed before retiring rollback generations")
        protected = set(read_pins()) | {ARCHIVE_RE.fullmatch(active)[1]}
        ordered = sorted(newest, key=lambda s: (newest[s][0], s), reverse=True)
        completed = [s for s in ordered if s not in protected and all(
            name in self.assets and matches_asset(self.assets[name], spec, self.api.asset_digest)
            for name, spec in newest[s][1].items())]
        # Reader pins provide additional retention and do not reduce the
        # rollback reserve available to a reader with no explicit lease.
        protected.update(completed[:retain - 1])
        for stem in reversed(ordered):
            retired_at, refs = newest[stem]
            if stem in protected or retired_at > cutoff:
                continue
            group = [self.assets[name] for name in refs if name in self.assets]
            if not all(timestamp(asset.updated_at) <= cutoff and
                       matches_asset(asset, refs[asset.name], self.api.asset_digest) for asset in group):
                continue
            for asset in group:
                self.api.delete(asset)
                del self.assets[asset.name]
        for receipt, stem, retired_at, former_refs in backups:
            if (stem not in protected and retired_at <= cutoff and
                    f"treedb-index-{stem}.tar.zst" not in self.assets and
                    self.assets.keys().isdisjoint(former_refs)):
                self.api.delete(receipt)
                del self.assets[receipt.name]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", default=os.environ.get("GH_REPO", ""), help="GitHub owner/repo")
    parser.add_argument("--tag", required=True)
    parser.add_argument("--dir", type=Path, required=True)
    parser.add_argument("--remote", action="store_true")
    parser.add_argument("--pins", default="", help="space-separated generation stems with active reader leases")
    parser.add_argument("--pins-file", type=Path, help="file of active reader stems rechecked before retirement")
    parser.add_argument("--reclaim-expired-orphans", action="store_true",
                        help="attest that all tag publishers follow the documented manifest and CI namespace rules")
    parser.add_argument("--retain", type=int, default=3, help="number of completed generations to keep (minimum 3)")
    parser.add_argument("--apply", metavar="PLAN_ID", help="apply a matching plan while holding the tag's writer lock")
    parser.add_argument("--serialized", action="store_true", help="confirm the caller holds the sole writer slot for the tag")
    args = parser.parse_args()
    if args.apply and not args.serialized:
        parser.error("--apply requires --serialized with the tag's writer lock held")
    def read_pins():
        pins = set(args.pins.split())
        if args.pins_file:
            pins.update(args.pins_file.read_text().split())
        if any(not ARCHIVE_RE.fullmatch(f"treedb-index-{pin}.tar.zst") or ".." in pin for pin in pins):
            raise UnsafeRelease("reader pins must contain exact generation stems")
        return pins

    pins = read_pins()

    if re.fullmatch(r"[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+", args.repo) is None:
        parser.error("--repo must name a GitHub owner/repository")
    api = GitHubTransport(args.repo, args.tag)
    raw, stem, files, checksum = load_pack(args.dir, args.remote)
    inventory = snapshot(api)
    transaction = Transaction(api, inventory, stem, raw, checksum)
    plan = build_plan(inventory, raw, stem, files, checksum, pins, args.reclaim_expired_orphans,
                      datetime.now(timezone.utc), transaction.reserved(), api.asset_digest)
    plan["retain"] = max(3, args.retain)
    plan["id"] = digest(json.dumps(plan, sort_keys=True).encode())
    if not args.apply:
        print(json.dumps(plan, indent=2))
        return
    if args.apply != plan["id"]:
        raise UnsafeRelease("supplied plan no longer matches the pack and live release")
    for name, spec in files.items():
        if name.endswith(".tar.zst.sha256"):
            continue
        with (args.dir / name).open("rb") as asset:
            local = hashlib.sha256()
            while chunk := asset.read(1 << 20):
                local.update(chunk)
            local_digest = local.hexdigest()
        if local_digest != spec.sha256:
            raise UnsafeRelease(f"local asset digest changed: {name}")
    if read_pins() != pins:
        raise UnsafeRelease("reader pins changed before publication")
    transaction.inventory = prune(api, inventory, plan)
    transaction.publish(args.dir, files, read_pins, plan["retain"])


if __name__ == "__main__":
    try:
        main()
    except (KeyError, TypeError, ValueError, OSError, RequestError) as err:
        sys.exit(f"release preflight: {err}")
