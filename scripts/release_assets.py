#!/usr/bin/env python3
"""Plan physical TreeDB publication on a serialized GitHub release tag."""

from __future__ import annotations

import argparse
from collections import defaultdict
from dataclasses import asdict, dataclass
from datetime import datetime, timedelta, timezone
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys
from urllib.parse import quote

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

    @classmethod
    def parse(cls, a):
        asset = cls(a["id"], a["name"], a["size"], a["state"], a["created_at"], a["updated_at"], a.get("digest"))
        if type(asset.id) is not int or asset.id <= 0 or type(asset.size) is not int or asset.size < 0:
            raise UnsafeRelease(f"invalid asset ID or size for {asset.name!r}")
        if not isinstance(asset.name, str) or not asset.name:
            raise UnsafeRelease("invalid release asset name")
        return asset


@dataclass(frozen=True)
class Inventory:
    release_id: int
    assets: dict
    manifest: bytes | None

    def fingerprint(self):
        return digest(json.dumps({
            "release_id": self.release_id,
            "assets": [asdict(self.assets[name]) for name in sorted(self.assets)],
            "manifest_sha256": digest(self.manifest) if self.manifest is not None else None,
        }, sort_keys=True).encode())


class GitHub:
    def __init__(self, repo, tag):
        if re.fullmatch(r"[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+", repo) is None:
            raise UnsafeRelease(f"invalid GitHub repository: {repo!r}")
        self.repo = repo
        self.tag = tag
        self.path = f"repos/{repo}/releases"

    def api(self, path, *args):
        return subprocess.run(["gh", "api", path, *args], check=True,
                              stdout=subprocess.PIPE, timeout=90).stdout

    def release(self):
        return json.loads(self.api(f"{self.path}/tags/{quote(self.tag, safe='')}"))

    def asset_page(self, release_id, page):
        return json.loads(self.api(f"{self.path}/{release_id}/assets?per_page=100&page={page}"))

    def read_asset(self, asset):
        if asset.state != "uploaded" or not 0 < asset.size <= MANIFEST_LIMIT:
            raise UnsafeRelease(f"invalid metadata asset: {asset.name}")
        raw = self.api(f"{self.path}/assets/{asset.id}", "-H", "Accept: application/octet-stream")
        if len(raw) != asset.size or (asset.digest and asset.digest != f"sha256:{digest(raw)}"):
            raise UnsafeRelease(f"bytes changed while reading {asset.name}")
        return raw

    def delete(self, asset):
        self.api(f"{self.path}/assets/{asset.id}", "-X", "DELETE")


def snapshot(api):
    release_id = api.release()["id"]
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
    raw = api.read_asset(assets[MANIFEST]) if MANIFEST in assets else None
    return Inventory(release_id, assets, raw)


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


def build_plan(inventory, raw, stem, files, checksum, pins, reclaim, now, reserved=None):
    protected_stems = {stem, *pins}
    if inventory.manifest is not None:
        live = parse_manifest(inventory.manifest)
        active, references, _ = immutable_files(live, bool(live.get("remote_index_archive_name")))
        protected_stems.add(active)
        # Some historical publishers only exposed the convenience checksum.
        versioned_checksum = live["archive_name"] + ".sha256"
        for name, spec in references.items():
            if name == versioned_checksum and name not in inventory.assets:
                name = CHECKSUM
            asset = inventory.assets.get(name)
            if not asset or asset.state != "uploaded" or asset.size != spec.bytes:
                raise UnsafeRelease(f"live manifest asset missing or incomplete: {name}")
            if asset.digest and asset.digest != f"sha256:{spec.sha256}":
                raise UnsafeRelease(f"live manifest asset digest mismatch: {name}")

    upload = []
    for name, spec in files.items():
        asset = inventory.assets.get(name)
        if not asset:
            upload.append(name)
        elif (asset.state, asset.size, asset.digest) != ("uploaded", spec.bytes, f"sha256:{spec.sha256}"):
            raise UnsafeRelease(f"immutable asset collision cannot be verified: {name}")

    metadata = {MANIFEST: len(raw), CHECKSUM: len(checksum)}
    metadata.update(reserved or {})
    for name, size in metadata.items():
        required_size(size, name)
    additions = len(upload) + sum(name not in inventory.assets for name in metadata)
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
        "upload_bytes": sum(files[name].bytes for name in upload) + sum(metadata.values()),
        "manifest_sha256": digest(raw),
        "reader_pins": sorted(pins),
    }
    plan["id"] = digest(json.dumps(plan, sort_keys=True).encode())
    return plan


def prune(api, inventory, plan):
    if snapshot(api) != inventory:
        raise UnsafeRelease("release inventory or live manifest changed before writes")
    if not plan["delete"]:
        return
    remaining = inventory.assets.copy()
    for name in plan["delete"]:
        api.delete(remaining.pop(name))
    if snapshot(api) != Inventory(inventory.release_id, remaining, inventory.manifest):
        raise UnsafeRelease("release inventory or live manifest changed while pruning")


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


def upload(api, *paths, clobber=False):
    args = ["gh", "release", "upload", "--repo", api.repo]
    if clobber:
        args.append("--clobber")
    subprocess.run([*args, "--", api.tag, *map(str, paths)], check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", default=os.environ.get("GH_REPO", ""), help="GitHub owner/repo")
    parser.add_argument("--tag", required=True)
    parser.add_argument("--dir", type=Path, required=True)
    parser.add_argument("--remote", action="store_true")
    parser.add_argument("--pins", default="", help="space-separated generation stems with active reader leases")
    parser.add_argument("--reclaim-expired-orphans", action="store_true",
                        help="attest that all tag publishers follow the documented manifest and CI namespace rules")
    parser.add_argument("--apply", metavar="PLAN_ID", help="apply a matching plan while holding the tag's writer lock")
    parser.add_argument("--serialized", action="store_true", help="confirm the caller holds the sole writer slot for the tag")
    args = parser.parse_args()
    if args.apply and not args.serialized:
        parser.error("--apply requires --serialized with the tag's writer lock held")
    pins = args.pins.split()
    if any(not ARCHIVE_RE.fullmatch(f"treedb-index-{pin}.tar.zst") or ".." in pin for pin in pins):
        parser.error("--pins must contain exact generation stems")

    api = GitHub(args.repo, args.tag)
    raw, stem, files, checksum = load_pack(args.dir, args.remote)
    inventory = snapshot(api)
    plan = build_plan(inventory, raw, stem, files, checksum, pins,
                      args.reclaim_expired_orphans, datetime.now(timezone.utc))
    if not args.apply:
        print(json.dumps(plan, indent=2))
        return
    if args.apply != plan["id"]:
        raise UnsafeRelease("supplied plan no longer matches the pack and live release")
    prune(api, inventory, plan)
    versioned_checksum = args.dir / (parse_manifest(raw)["archive_name"] + ".sha256")
    versioned_checksum.write_bytes(checksum)
    if plan["upload"]:
        upload(api, *(args.dir / name for name in plan["upload"]))
    upload(api, args.dir / MANIFEST, clobber=True)
    upload(api, args.dir / CHECKSUM, clobber=True)


if __name__ == "__main__":
    try:
        main()
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError) as err:
        sys.exit(f"release preflight: {err}")
