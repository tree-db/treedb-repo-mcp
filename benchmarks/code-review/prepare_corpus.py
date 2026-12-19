#!/usr/bin/env python3
"""Code Review Benchmark Corpus Provisioning, Manifest Validation & Zero-Leakage Guard.

Stdlib-only Python 3 tooling for tree-db/treedb-repo-mcp#429 (Wave 1A).

Capabilities:
  - --validate-manifests: offline structural, count, and schema validation for
    martian_n20_pilot.json, martian_n50_full.json, fresh_and_clean_n20.json,
    memory_drift_n15.json, and qualify_n8.json.
  - --prepare-repos: shallow, commit-exact isolated repository checkouts pinned
    to each task's base_sha and head_sha without post-head_sha refs or tags,
    followed immediately by validate_zero_leakage().
  - --validate-zero-leakage: standalone zero-leakage verification against a
    trial repo checkout and optional TreeDB data_dir.
  - --refresh-martian: online manifest generator pulling MIT-licensed
    withmartian/code-review-benchmark offline golden_comments via `gh api`
    and pinning exact base_sha / head_sha commits.
"""

from __future__ import annotations

import argparse
import base64
import codecs
import gzip
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Sequence

SCHEMA_VERSION = "1.0"
UPSTREAM_MARTIAN_REPO = "withmartian/code-review-benchmark"
UPSTREAM_MARTIAN_LICENSE = "MIT"

MARTIAN_GROUPS: tuple[tuple[str, str, str], ...] = (
    ("grafana", "grafana.json", "go"),
    ("sentry", "sentry.json", "python"),
    ("cal_dot_com", "cal_dot_com.json", "typescript"),
    ("keycloak", "keycloak.json", "java"),
    ("discourse", "discourse.json", "ruby"),
)

VALID_SEVERITIES = frozenset({"Critical", "High", "Medium", "Low"})
VALID_CATEGORIES = frozenset(
    {
        "bug",
        "security",
        "concurrency",
        "data",
        "api",
        "perf",
        "test_gap",
        "doc_defect",
        "style",
        "speculative",
    }
)
STRICT_CATEGORIES = frozenset({"bug", "security", "concurrency", "data", "api"})

SHA40_RE = re.compile(r"^[0-9a-f]{40}$")
PR_URL_RE = re.compile(r"^https://github\.com/([^/]+/[^/]+)/pull/(\d+)$")
REPO_SLUG_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
SAFE_TASK_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
WS_RUN_RE = re.compile(r"\s+")
JSON_ESCAPE_RE = re.compile(r'\\(?:["\\/bfnrt]|u[0-9a-fA-F]{4})')
JSON_TRAILING_UNICODE_RE = re.compile(r"u[0-9a-fA-F]{0,3}$")
_JSON_SIMPLE_ESCAPES = {
    '\\"': '"',
    "\\\\": "\\",
    "\\/": "/",
    "\\b": " ",
    "\\f": " ",
    "\\n": " ",
    "\\r": " ",
    "\\t": " ",
}

ZSTD_MAGIC = b"\x28\xb5\x2f\xfd"
GZIP_MAGIC = b"\x1f\x8b"
COMPRESSED_SUFFIXES = frozenset({".zst", ".zstd", ".s2", ".snappy", ".lz4", ".xz", ".bz2", ".zip"})
TREEDB_OPAQUE_STORE_FILES = frozenset({"index.db"})
TREEDB_VALUE_LOG_RE = re.compile(r"^value-[0-9A-Za-z_.-]+\.log$")
TREEDB_WAL_LOG_RE = re.compile(r"^(?:commit|wal)-[0-9A-Za-z_.-]+\.log$")
TREEDB_INTERNAL_SUBDIRS = frozenset({"maindb", "dictdb", "templatedb", "wal", "value_vlog", "leaf_vlog"})

DEFAULT_MANIFESTS_DIR = Path(__file__).resolve().parent / "manifests"
EXPECTED_MANIFEST_FILES = {
    "martian_n20": "martian_n20_pilot.json",
    "martian_n50": "martian_n50_full.json",
    "fresh_clean": "fresh_and_clean_n20.json",
    "memory_drift": "memory_drift_n15.json",
    "qualify_n8": "qualify_n8.json",
}
VALID_QUAL_BUCKETS = frozenset({"hard_multifile", "clean_control", "claim_or_test_gap"})

PSEUDO_REF_FILES = (
    "FETCH_HEAD",
    "ORIG_HEAD",
    "MERGE_HEAD",
    "CHERRY_PICK_HEAD",
    "REVERT_HEAD",
    "BISECT_HEAD",
)

GIT_REPO_LOCAL_ENV_VARS = (
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_INDEX_FILE",
    "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    "GIT_COMMON_DIR",
    "GIT_NAMESPACE",
    "GIT_SUPER_PREFIX",
    "GIT_PREFIX",
)

TREEDB_DB_DIR_MARKERS = (
    "maindb",
    "index.db",
    "durability_profile.json",
    "value_vlog",
    "leaf_vlog",
)
VALID_EXPORT_RECORD_KEYS = frozenset(
    {"type", "collection", "collections", "doc", "document", "docs", "version", "format", "schema"}
)


class CorpusError(RuntimeError):
    """Raised when manifest validation or corpus provisioning fails."""


class LeakageError(CorpusError):
    """Raised (fail-closed) when any zero-leakage invariant is violated."""


def _is_sha40(value: Any) -> bool:
    return isinstance(value, str) and bool(SHA40_RE.match(value))


def _normalize_ws(text: str) -> str:
    return " ".join(text.split())


def _sanitized_git_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    """Return a subprocess environment cleared of repository-local Git overrides."""
    env = dict(os.environ)
    for var in GIT_REPO_LOCAL_ENV_VARS:
        env.pop(var, None)
    env.setdefault("GIT_TERMINAL_PROMPT", "0")
    if extra:
        env.update(extra)
    return env


def _run_cmd(
    cmd: Sequence[str],
    *,
    cwd: Path | str | None = None,
    check: bool = True,
) -> subprocess.CompletedProcess[str]:
    env = _sanitized_git_env()
    proc = subprocess.run(
        list(cmd),
        cwd=str(cwd) if cwd is not None else None,
        capture_output=True,
        text=True,
        env=env,
    )
    if check and proc.returncode != 0:
        raise CorpusError(
            f"command failed (rc={proc.returncode}): {' '.join(cmd)}\n"
            f"stdout: {proc.stdout.strip()}\nstderr: {proc.stderr.strip()}"
        )
    return proc


def _git(repo_dir: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return _run_cmd(["git", "-C", str(repo_dir), *args], check=check)


def _git_is_ancestor(repo_dir: Path, ancestor: str, descendant: str) -> bool:
    proc = _git(repo_dir, "merge-base", "--is-ancestor", ancestor, descendant, check=False)
    return proc.returncode == 0


def _git_commit_timestamp(repo_dir: Path, sha: str) -> int | None:
    proc = _git(repo_dir, "show", "-s", "--format=%ct", sha, check=False)
    if proc.returncode != 0:
        return None
    raw = proc.stdout.strip()
    try:
        return int(raw)
    except ValueError:
        return None


def _git_commit_exists(repo_dir: Path, sha: str) -> bool:
    proc = _git(repo_dir, "cat-file", "-t", sha, check=False)
    return proc.returncode == 0 and proc.stdout.strip() == "commit"


def _raw_commit_parents(repo_dir: Path, sha: str) -> list[str]:
    """Read raw parent SHAs directly from a commit object (ignoring .git/shallow grafts).

    Reads stdout as raw bytes and decodes only the ASCII header section before the first
    blank line so legacy-encoded (e.g. ISO-8859-1) commit messages cannot cause decode errors.
    """
    env = _sanitized_git_env()
    proc = subprocess.run(
        ["git", "-C", str(repo_dir), "cat-file", "commit", sha],
        capture_output=True,
        text=False,
        env=env,
    )
    if proc.returncode != 0:
        return []
    header_bytes = proc.stdout.split(b"\n\n", 1)[0]
    parents: list[str] = []
    for line in header_bytes.decode("ascii", errors="ignore").splitlines():
        if line.startswith("parent "):
            psha = line.split(" ", 1)[1].strip().lower()
            if _is_sha40(psha):
                parents.append(psha)
    return parents


def _raw_commit_is_ancestor(
    repo_dir: Path,
    ancestor: str,
    descendant: str,
    *,
    max_nodes: int = 4096,
) -> bool:
    """Check commit ancestry via raw commit objects, immune to .git/shallow grafts."""
    anc = ancestor.strip().lower()
    desc = descendant.strip().lower()
    if anc == desc:
        return _git_commit_exists(repo_dir, anc)
    visited: set[str] = {desc}
    queue: list[str] = [desc]
    idx = 0
    while idx < len(queue) and len(visited) <= max_nodes:
        cur = queue[idx]
        idx += 1
        for parent in _raw_commit_parents(repo_dir, cur):
            if parent == anc:
                return True
            if parent not in visited and _git_commit_exists(repo_dir, parent):
                visited.add(parent)
                queue.append(parent)
    return False


def _git_has_merge_base(repo_dir: Path, sha_a: str, sha_b: str) -> bool:
    proc = _git(repo_dir, "merge-base", sha_a, sha_b, check=False)
    return proc.returncode == 0 and _is_sha40(proc.stdout.strip().lower())


def _git_is_shallow(repo_dir: Path) -> bool:
    proc = _git(repo_dir, "rev-parse", "--is-shallow-repository", check=False)
    return proc.returncode == 0 and proc.stdout.strip() == "true"


def _collect_leakage_needles(task: dict[str, Any]) -> list[tuple[str, str]]:
    """Build (label, needle) pairs that must never appear in workspace or data_dir."""
    needles: list[tuple[str, str]] = []
    seen: set[str] = set()

    def add(label: str, text: str) -> None:
        cleaned = text.strip()
        if not cleaned:
            return
        key = f"{label}:{cleaned.lower()}"
        if key in seen:
            return
        seen.add(key)
        needles.append((label, cleaned))

    for fix_sha in task.get("fix_commit_shas") or []:
        if isinstance(fix_sha, str) and _is_sha40(fix_sha.lower()):
            add("fix_commit_sha", fix_sha.lower())

    for idx, gc in enumerate(task.get("golden_comments") or []):
        comment = gc.get("comment") if isinstance(gc, dict) else None
        if not isinstance(comment, str):
            continue
        norm = _normalize_ws(comment)
        if len(norm) >= 24:
            add(f"golden_comment[{idx}]", norm)
        # Distinctive prefix catches partial or wrapped copies of golden prose
        # while avoiding accidental collisions with short identifiers.
        if len(norm) >= 64:
            prefix = norm[:72].rsplit(" ", 1)[0]
            if len(prefix) >= 44 and len(prefix.split()) >= 6:
                add(f"golden_comment_prefix[{idx}]", prefix)

    for idx, rc in enumerate(task.get("review_comments") or []):
        text = rc.get("body") if isinstance(rc, dict) else rc
        if isinstance(text, str):
            norm = _normalize_ws(text)
            if len(norm) >= 24:
                add(f"review_comment[{idx}]", norm)

    for idx, sub in enumerate(task.get("forbidden_substrings") or []):
        if isinstance(sub, str) and len(sub.strip()) >= 8:
            add(f"forbidden_substring[{idx}]", sub.strip())

    return needles


def _scan_stream_for_needles(
    fh: Any,
    byte_needles: Sequence[tuple[str, bytes]],
    text_needles: Sequence[tuple[str, str]],
    *,
    chunk_size: int = 1024 * 1024,
    detect_zstd: bool = False,
) -> tuple[tuple[str, str] | None, bool]:
    """Stream-scan a binary file-like object for raw byte and whitespace-normalized text leaks.

    Returns ((label, matched) | None, saw_zstd_magic).
    Uses O(chunk_size) memory for arbitrarily large text or binary files.
    """
    max_byte_len = max((len(b) for _, b in byte_needles), default=0)
    byte_overlap = max(max_byte_len + 64, 256)
    lower_byte_needles = [(label, b.lower()) for label, b in byte_needles]

    max_text_len = max((len(s) for _, s in text_needles), default=0)
    text_overlap = max(max_text_len + 64, 256)
    lower_text_needles = [(label, s.lower()) for label, s in text_needles]

    def _decode_json_escape(match: re.Match[str]) -> str:
        tok = match.group(0)
        if tok in _JSON_SIMPLE_ESCAPES:
            return _JSON_SIMPLE_ESCAPES[tok]
        try:
            return chr(int(tok[2:], 16))
        except ValueError:
            return tok

    prev_bytes = b""
    prev_norm_text = ""
    prev_unesc_text = ""
    pending_esc = ""
    utf8_decoder = codecs.getincrementaldecoder("utf-8")(errors="ignore")
    is_binary = False
    saw_zstd = False

    def _scan_decoded_text(decoded: str, *, final: bool = False) -> tuple[str, str] | None:
        nonlocal prev_norm_text, prev_unesc_text, pending_esc
        if decoded:
            chunk_norm = WS_RUN_RE.sub(" ", decoded).lower()
            if prev_norm_text.endswith(" ") and chunk_norm.startswith(" "):
                chunk_norm = chunk_norm[1:]
            text_window = prev_norm_text + chunk_norm
            for label, needle_str in lower_text_needles:
                if needle_str in text_window:
                    return label, needle_str
            prev_norm_text = (
                text_window[-text_overlap:] if len(text_window) > text_overlap else text_window
            )

        # Also scan JSON-unescaped text (preserving complete \", \n, \\, \uXXXX across chunks)
        raw_for_unesc = pending_esc + decoded
        if not raw_for_unesc:
            return None
        if final:
            process_part, pending_esc = raw_for_unesc, ""
        else:
            def _count_preceding_backslashes(s: str, end_idx: int) -> int:
                n = 0
                i = end_idx - 1
                while i >= 0 and s[i] == "\\":
                    n += 1
                    i -= 1
                return n

            bs_count = _count_preceding_backslashes(raw_for_unesc, len(raw_for_unesc))
            if bs_count % 2 == 1:
                process_part, pending_esc = raw_for_unesc[:-1], raw_for_unesc[-1:]
            else:
                m_uni = JSON_TRAILING_UNICODE_RE.search(raw_for_unesc[-4:])
                if m_uni:
                    u_pos = len(raw_for_unesc) - len(m_uni.group(0))
                    if _count_preceding_backslashes(raw_for_unesc, u_pos) % 2 == 1:
                        cut = u_pos - 1
                        process_part, pending_esc = raw_for_unesc[:cut], raw_for_unesc[cut:]
                    else:
                        process_part, pending_esc = raw_for_unesc, ""
                else:
                    process_part, pending_esc = raw_for_unesc, ""

        unesc = JSON_ESCAPE_RE.sub(_decode_json_escape, process_part)
        unesc_norm = WS_RUN_RE.sub(" ", unesc).lower()
        if prev_unesc_text.endswith(" ") and unesc_norm.startswith(" "):
            unesc_norm = unesc_norm[1:]
        unesc_window = prev_unesc_text + unesc_norm
        for label, needle_str in lower_text_needles:
            if needle_str in unesc_window:
                return label, needle_str
        prev_unesc_text = (
            unesc_window[-text_overlap:] if len(unesc_window) > text_overlap else unesc_window
        )
        return None

    first_chunk = fh.read(chunk_size)
    if b"\x00" in first_chunk:
        is_binary = True

    buf = first_chunk
    while buf:
        raw_window = prev_bytes + buf
        if detect_zstd and not saw_zstd and ZSTD_MAGIC in raw_window:
            saw_zstd = True

        if lower_byte_needles:
            lower_window = raw_window.lower()
            for label, needle_bytes in lower_byte_needles:
                if needle_bytes in lower_window:
                    return (label, needle_bytes.decode("utf-8", errors="replace")), saw_zstd

        if not is_binary and lower_text_needles:
            if b"\x00" in buf:
                is_binary = True
            else:
                decoded = utf8_decoder.decode(buf, final=False)
                hit = _scan_decoded_text(decoded, final=False)
                if hit is not None:
                    return hit, saw_zstd

        prev_bytes = buf[-byte_overlap:] if len(buf) > byte_overlap else buf
        buf = fh.read(chunk_size)

    if not is_binary and lower_text_needles:
        tail_decoded = utf8_decoder.decode(b"", final=True)
        hit = _scan_decoded_text(tail_decoded, final=True)
        if hit is not None:
            return hit, saw_zstd

    return None, saw_zstd


def _is_opaque_compressed_data_file(path: Path, saw_zstd: bool) -> bool:
    if saw_zstd:
        return True
    suffix = path.suffix.lower()
    if suffix in COMPRESSED_SUFFIXES:
        return True
    name = path.name
    if name in TREEDB_OPAQUE_STORE_FILES or TREEDB_VALUE_LOG_RE.match(name):
        return True
    return False


def _scan_file_for_needles(
    path: Path,
    byte_needles: Sequence[tuple[str, bytes]],
    text_needles: Sequence[tuple[str, str]],
    chunk_size: int = 1024 * 1024,
    *,
    check_opaque_compressed: bool = False,
) -> tuple[tuple[str, str] | None, bool]:
    """Stream-scan a regular file for raw byte or whitespace-normalized leaks.

    Transparently decompresses gzip streams; when check_opaque_compressed is True,
    reports whether the file contains zstd/TreeDB compressed storage that raw byte
    scanning alone cannot inspect.
    """
    if not byte_needles and not text_needles:
        return None, False

    try:
        with path.open("rb") as fh:
            magic = fh.read(4)
            fh.seek(0)
            if magic.startswith(GZIP_MAGIC) or path.suffix.lower() == ".gz":
                try:
                    with gzip.open(fh, "rb") as gz:
                        hit, saw_zstd = _scan_stream_for_needles(
                            gz,
                            byte_needles,
                            text_needles,
                            chunk_size=chunk_size,
                            detect_zstd=check_opaque_compressed,
                        )
                    return hit, (check_opaque_compressed and saw_zstd)
                except (OSError, EOFError, gzip.BadGzipFile) as exc:
                    raise LeakageError(
                        f"failed decompressing gzip file {path} during zero-leakage scan: {exc}"
                    ) from exc

            hit, saw_zstd = _scan_stream_for_needles(
                fh,
                byte_needles,
                text_needles,
                chunk_size=chunk_size,
                detect_zstd=check_opaque_compressed,
            )
    except OSError as exc:
        raise LeakageError(f"failed reading {path} during zero-leakage scan: {exc}") from exc

    opaque = check_opaque_compressed and _is_opaque_compressed_data_file(path, saw_zstd)
    return hit, opaque


def _scan_tree_for_needles(
    root: Path,
    needles: Sequence[tuple[str, str]],
    *,
    skip_git_dir: bool,
    scope_name: str,
    check_opaque_compressed: bool = False,
    reject_symlinks: bool = False,
) -> list[str]:
    """Scan all regular files under root for leakage needles; return opaque compressed relpaths."""
    if not root.exists() or not root.is_dir():
        raise LeakageError(f"{scope_name} does not exist or is not a directory: {root}")
    if not needles and not reject_symlinks:
        return []
    byte_needles = [(label, n.encode("utf-8")) for label, n in needles]
    text_needles = [(label, _normalize_ws(n)) for label, n in needles if label != "fix_commit_sha"]
    opaque_files: list[str] = []

    def _on_walk_error(exc: OSError) -> None:
        raise LeakageError(f"failed traversing {scope_name} under {root}: {exc}") from exc

    for dirpath, dirnames, filenames in os.walk(root, followlinks=False, onerror=_on_walk_error):
        if skip_git_dir and ".git" in dirnames:
            dirnames.remove(".git")
        dirnames.sort()
        filenames.sort()
        if reject_symlinks:
            for dname in dirnames:
                dpath = Path(dirpath) / dname
                if dpath.is_symlink():
                    raise LeakageError(f"symlink not permitted in trial {scope_name}: {dpath}")
        for fname in filenames:
            fpath = Path(dirpath) / fname
            if fpath.is_symlink():
                if reject_symlinks:
                    raise LeakageError(f"symlink not permitted in trial {scope_name}: {fpath}")
                continue
            if not fpath.is_file() or not needles:
                continue
            hit, is_opaque = _scan_file_for_needles(
                fpath,
                byte_needles,
                text_needles,
                check_opaque_compressed=check_opaque_compressed,
            )
            rel = str(fpath.relative_to(root))
            if hit is not None:
                label, matched = hit
                raise LeakageError(
                    f"leaked {label} detected in {scope_name} file '{rel}': {matched[:96]!r}"
                )
            if is_opaque:
                opaque_files.append(rel)
    return opaque_files


def _find_treedb_roots(data_path: Path) -> list[Path]:
    """Locate TreeDB database root directories inside data_path (pruning nested subdirs)."""
    roots: list[Path] = []

    def _on_walk_error(exc: OSError) -> None:
        raise LeakageError(f"failed traversing data_dir under {data_path}: {exc}") from exc

    for dirpath, dirnames, filenames in os.walk(data_path, followlinks=False, onerror=_on_walk_error):
        cur = Path(dirpath)
        dirnames.sort()
        filenames.sort()
        has_marker = any(m in dirnames or m in filenames for m in TREEDB_DB_DIR_MARKERS) or any(
            TREEDB_VALUE_LOG_RE.match(f) for f in filenames
        )
        if has_marker:
            roots.append(cur)
            # Prune subdirectories inside this TreeDB DB root (maindb/, wal/, value_vlog/, etc.)
            dirnames[:] = []
    return roots


def _scan_json_value_for_needles(
    value: Any,
    lower_needles: Sequence[tuple[str, str]],
) -> tuple[str, str] | None:
    """Recursively inspect decoded JSON strings against normalized leakage needles."""
    stack: list[Any] = [value]
    while stack:
        cur = stack.pop()
        if isinstance(cur, str):
            raw_low = cur.lower()
            norm_low = _normalize_ws(cur).lower()
            for label, needle_low in lower_needles:
                if needle_low in raw_low or needle_low in norm_low:
                    return label, needle_low
        elif isinstance(cur, dict):
            for k, v in cur.items():
                if isinstance(k, str):
                    stack.append(k)
                stack.append(v)
        elif isinstance(cur, list):
            stack.extend(cur)
    return None


def _is_treedb_managed_store_file(rel_to_db_root: Path) -> bool:
    """Return True only for actual TreeDB storage files covered by `db export-jsonl`."""
    if not rel_to_db_root.parts:
        return False
    parent_parts = rel_to_db_root.parts[:-1]
    if any(part not in TREEDB_INTERNAL_SUBDIRS for part in parent_parts):
        return False
    name = rel_to_db_root.name
    if Path(name).suffix.lower() in COMPRESSED_SUFFIXES:
        return False
    return (
        name in TREEDB_OPAQUE_STORE_FILES
        or name == "LOCK"
        or name.startswith("MANIFEST")
        or bool(TREEDB_VALUE_LOG_RE.match(name))
        or bool(TREEDB_WAL_LOG_RE.match(name))
    )


def _verify_treedb_data_dir_decoded(
    treedb_bin: Path | str,
    data_path: Path,
    opaque_files: Sequence[str],
    needles: Sequence[tuple[str, str]],
) -> None:
    """Decode and scan ALL TreeDB collections (including agent_memories) via `db export-jsonl`.

    Fails closed if:
      - any opaque/compressed file is not a TreeDB-managed store file inside a detected DB root
        (rejecting stray archives such as `.zst`/`.zip` even beneath a DB root),
      - `treedb-repo-mcp db export-jsonl` exits non-zero or emits empty/header-only/invalid JSONL,
      - any decoded collection document (repo chunks, GitHub items/comments, agent_memories,
        etc.) contains an exact normalized leakage needle or fix commit SHA.
    """
    db_roots = _find_treedb_roots(data_path)
    roots_to_scan: list[Path] = []
    uncovered_opaque: list[str] = []

    for rel in opaque_files:
        fpath = (data_path / rel).resolve()
        matched_root: Path | None = None
        for root in db_roots:
            root_res = root.resolve()
            try:
                rel_in_root = fpath.relative_to(root_res)
            except ValueError:
                continue
            if _is_treedb_managed_store_file(rel_in_root):
                matched_root = root_res
                break
        if matched_root is None:
            uncovered_opaque.append(rel)
        elif matched_root not in roots_to_scan:
            roots_to_scan.append(matched_root)

    if uncovered_opaque:
        preview = ", ".join(uncovered_opaque[:3])
        raise LeakageError(
            f"non-TreeDB compressed/opaque files in data_dir cannot be decoded ({preview})"
        )
    if not roots_to_scan:
        raise LeakageError(
            f"no TreeDB database roots found to decode opaque files in data_dir {data_path}"
        )

    lower_needles = [(label, _normalize_ws(n).lower()) for label, n in needles]
    bin_path = str(treedb_bin)
    env = _sanitized_git_env()

    for db_root in roots_to_scan:
        cmd = [
            bin_path,
            "db",
            "export-jsonl",
            "--db",
            str(db_root),
            "--out",
            "-",
            "--compression",
            "none",
        ]
        with tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as stderr_fh:
            try:
                proc_cm = subprocess.Popen(
                    cmd,
                    stdout=subprocess.PIPE,
                    stderr=stderr_fh,
                    text=True,
                    encoding="utf-8",
                    errors="replace",
                    env=env,
                )
            except OSError as exc:
                raise LeakageError(
                    f"failed launching treedb_bin {bin_path!r} for decoded verification: {exc}"
                ) from exc

            with proc_cm as proc:
                assert proc.stdout is not None
                valid_records = 0
                saw_non_header = False
                try:
                    for lineno, line in enumerate(proc.stdout, start=1):
                        stripped = line.strip()
                        if not stripped:
                            continue
                        try:
                            record = json.loads(stripped)
                        except json.JSONDecodeError as exc:
                            raise LeakageError(
                                f"treedb db export-jsonl returned invalid JSON on line {lineno} for {db_root}: {exc}"
                            ) from exc
                        if not isinstance(record, dict) or not VALID_EXPORT_RECORD_KEYS.intersection(record.keys()):
                            raise LeakageError(
                                f"treedb db export-jsonl returned unrecognized record on line {lineno} for {db_root}"
                            )
                        valid_records += 1
                        if record.get("type") != "header":
                            saw_non_header = True
                        hit = _scan_json_value_for_needles(record, lower_needles)
                        if hit is not None:
                            label, matched = hit
                            col = record.get("collection") or record.get("type") or "unknown"
                            raise LeakageError(
                                f"leaked {label} detected in decoded TreeDB collection '{col}' "
                                f"under {db_root}: {matched[:96]!r}"
                            )
                except Exception:
                    proc.kill()
                    raise

                rc = proc.wait()
                stderr_fh.seek(0)
                stderr_text = stderr_fh.read().strip()
                if rc != 0:
                    raise LeakageError(
                        f"treedb db export-jsonl failed (rc={rc}) for {db_root}: {stderr_text}"
                    )
                if valid_records == 0 or not saw_non_header:
                    raise LeakageError(
                        f"treedb db export-jsonl returned incomplete export (no data/footer records) for {db_root}"
                    )


def validate_zero_leakage(
    repo_dir: Path | str,
    base_sha: str,
    head_sha: str,
    task: dict[str, Any] | None = None,
    data_dir: Path | str | None = None,
    *,
    treedb_bin: Path | str | None = None,
) -> dict[str, Any]:
    """Fail-closed zero-leakage validator for a prepared review trial checkout.

    Raises LeakageError if:
      - repo_dir is not a valid git worktree root or HEAD != head_sha,
      - base_sha is missing, invalid, or equal to head_sha,
      - head_sha is an ancestor of base_sha (inverted SHAs) or commit ordering
        cannot be verified via ancestry or a common merge-base,
      - any memory_rules[*].linked_commit_sha is not a verified ancestor of base_sha,
      - any commit newer than head_sha or outside allowed history is reachable
        via branch/tag/remote/pseudo refs or `git rev-list --all --reflog`,
      - any task fix_commit_shas exist in the git object database,
      - any target-PR golden comment, review comment, or fix commit SHA appears
        in the workspace files or optional TreeDB data_dir (failing closed on
        missing/non-directory data_dir or compressed TreeDB segments when no
        treedb_bin is provided to inspect decoded values),
      - the git working tree or index contains modified, staged, untracked, or
        ignored artifacts.
    """
    repo_path = Path(repo_dir).resolve()
    task = task or {}

    base_sha_norm = (base_sha or "").strip().lower()
    head_sha_norm = (head_sha or "").strip().lower()

    if not _is_sha40(base_sha_norm):
        raise LeakageError(f"invalid base_sha: {base_sha!r}")
    if not _is_sha40(head_sha_norm):
        raise LeakageError(f"invalid head_sha: {head_sha!r}")
    if base_sha_norm == head_sha_norm:
        raise LeakageError(f"base_sha and head_sha must differ (both {head_sha_norm})")

    if not repo_path.is_dir():
        raise LeakageError(f"repo_dir does not exist: {repo_path}")

    wt = _git(repo_path, "rev-parse", "--is-inside-work-tree", check=False)
    if wt.returncode != 0 or wt.stdout.strip() != "true":
        raise LeakageError(f"repo_dir is not a git worktree: {repo_path}")

    top_proc = _git(repo_path, "rev-parse", "--show-toplevel", check=False)
    if top_proc.returncode != 0:
        raise LeakageError(f"unable to resolve git worktree root for {repo_path}: {top_proc.stderr.strip()}")
    toplevel_path = Path(top_proc.stdout.strip()).resolve()
    if toplevel_path != repo_path:
        raise LeakageError(
            f"repo_dir must be a git worktree root (got {repo_path}, toplevel is {toplevel_path})"
        )

    actual_head_proc = _git(repo_path, "rev-parse", "HEAD", check=False)
    if actual_head_proc.returncode != 0:
        raise LeakageError(f"unable to resolve HEAD in {repo_path}: {actual_head_proc.stderr.strip()}")
    actual_head = actual_head_proc.stdout.strip().lower()
    if actual_head != head_sha_norm:
        raise LeakageError(
            f"HEAD mismatch in {repo_path}: expected {head_sha_norm}, got {actual_head}"
        )

    if not _git_commit_exists(repo_path, base_sha_norm):
        raise LeakageError(f"base_sha commit {base_sha_norm} is missing from {repo_path}")

    if _git_is_ancestor(repo_path, head_sha_norm, base_sha_norm) or _raw_commit_is_ancestor(
        repo_path, head_sha_norm, base_sha_norm
    ):
        raise LeakageError(
            f"inverted commit range: head_sha {head_sha_norm} is an ancestor of base_sha {base_sha_norm}"
        )

    base_ts = _git_commit_timestamp(repo_path, base_sha_norm)
    head_ts = _git_commit_timestamp(repo_path, head_sha_norm)

    ordering_verified = (
        _git_is_ancestor(repo_path, base_sha_norm, head_sha_norm)
        or _raw_commit_is_ancestor(repo_path, base_sha_norm, head_sha_norm)
        or _git_has_merge_base(repo_path, base_sha_norm, head_sha_norm)
    )
    if not ordering_verified:
        raise LeakageError(
            f"unverifiable commit ordering: no ancestry or common merge-base between "
            f"base_sha {base_sha_norm} (ts={base_ts}) and head_sha {head_sha_norm} (ts={head_ts})"
        )

    allowed_extra_commits: set[str] = {base_sha_norm, head_sha_norm}
    for ridx, rule in enumerate(task.get("memory_rules") or []):
        if not isinstance(rule, dict):
            continue
        raw_lsha = rule.get("linked_commit_sha")
        if raw_lsha is None or raw_lsha == "":
            continue
        lsha = str(raw_lsha).strip().lower()
        if not _is_sha40(lsha):
            raise LeakageError(f"invalid memory_rules[{ridx}].linked_commit_sha: {raw_lsha!r}")
        if lsha == head_sha_norm:
            raise LeakageError(
                f"memory rule linked_commit_sha {lsha} must be <= base_sha (cannot equal head_sha)"
            )
        if not _git_commit_exists(repo_path, lsha):
            raise LeakageError(
                f"memory rule linked_commit_sha {lsha} is missing from {repo_path}"
            )
        if lsha != base_sha_norm and not (
            _git_is_ancestor(repo_path, lsha, base_sha_norm)
            or _raw_commit_is_ancestor(repo_path, lsha, base_sha_norm)
        ):
            raise LeakageError(
                f"memory rule linked_commit_sha {lsha} is not a verified ancestor of base_sha {base_sha_norm}"
            )
        allowed_extra_commits.add(lsha)

    # 1. Check all refs (branches, tags, remotes, notes, stash, etc.) and pseudo-refs
    refs_proc = _git(
        repo_path,
        "for-each-ref",
        "--format=%(refname) %(objectname) %(*objectname)",
        check=True,
    )
    ref_commits: list[tuple[str, str]] = []
    for line in refs_proc.stdout.splitlines():
        parts = line.strip().split()
        if len(parts) < 2:
            continue
        refname = parts[0]
        target = (parts[2] if len(parts) >= 3 and parts[2] else parts[1]).lower()
        if _git_commit_exists(repo_path, target):
            ref_commits.append((refname, target))

    git_dir_proc = _git(repo_path, "rev-parse", "--git-dir", check=True)
    git_dir = Path(git_dir_proc.stdout.strip())
    if not git_dir.is_absolute():
        git_dir = (repo_path / git_dir).resolve()
    pseudo_commits: list[str] = []
    for pseudo in PSEUDO_REF_FILES:
        pfile = git_dir / pseudo
        if pfile.is_file():
            for line in pfile.read_text(encoding="utf-8", errors="ignore").splitlines():
                tok = line.strip().split()[0].lower() if line.strip() else ""
                if _is_sha40(tok) and _git_commit_exists(repo_path, tok):
                    ref_commits.append((pseudo, tok))
                    pseudo_commits.append(tok)

    for refname, commit_sha in ref_commits:
        if commit_sha != head_sha_norm and (
            _git_is_ancestor(repo_path, head_sha_norm, commit_sha)
            or _raw_commit_is_ancestor(repo_path, head_sha_norm, commit_sha)
        ):
            raise LeakageError(
                f"post-head_sha commit {commit_sha} reachable via ref {refname}"
            )
        if commit_sha not in allowed_extra_commits and not (
            _git_is_ancestor(repo_path, commit_sha, head_sha_norm)
            or _raw_commit_is_ancestor(repo_path, commit_sha, head_sha_norm)
        ):
            raise LeakageError(
                f"unallowed non-ancestor commit {commit_sha} reachable via ref {refname}"
            )
        if (
            head_ts is not None
            and commit_sha not in allowed_extra_commits
            and (ts := _git_commit_timestamp(repo_path, commit_sha)) is not None
            and ts > head_ts
        ):
            raise LeakageError(
                f"newer commit {commit_sha} (ts={ts} > head_ts={head_ts}) reachable via ref {refname}"
            )

    # 2. Batch-check all commits reachable via refs, reflogs, and pseudo-refs in O(1) git calls
    batch_rev_args = ["rev-list", "--all", "--reflog", *pseudo_commits]
    for allowed_sha in sorted(allowed_extra_commits):
        batch_rev_args.append(f"^{allowed_sha}")
    disallowed_proc = _git(repo_path, *batch_rev_args, check=True)
    disallowed = [line.strip().lower() for line in disallowed_proc.stdout.splitlines() if line.strip()]
    if disallowed:
        first_bad = disallowed[0]
        if _git_is_ancestor(repo_path, head_sha_norm, first_bad) or _raw_commit_is_ancestor(
            repo_path, head_sha_norm, first_bad
        ):
            raise LeakageError(
                f"post-head_sha descendant commit {first_bad} reachable in git history/reflog"
            )
        raise LeakageError(
            f"post-head_sha or unrelated commit {first_bad} reachable via git rev-list --all --reflog"
        )

    # 3. Check forbidden fix commit SHAs do not exist in local git object DB
    for fix_sha in task.get("fix_commit_shas") or []:
        fsha = str(fix_sha).strip().lower()
        if _is_sha40(fsha) and _git_commit_exists(repo_path, fsha):
            raise LeakageError(f"post-review fix commit {fsha} exists in git object database")

    # 3b. Verify NO unreferenced/loose/packed commit object in .git/objects lies outside allowed history
    _verify_no_unallowed_stored_commits(repo_path, allowed_extra_commits)

    # 4. Scan workspace (excluding .git) and optional TreeDB data_dir for leaked text/SHAs
    needles = _collect_leakage_needles(task)
    _scan_tree_for_needles(repo_path, needles, skip_git_dir=True, scope_name="workspace")
    checked_data_dir: str | None = None
    if data_dir is not None:
        raw_data_path = Path(data_dir)
        if raw_data_path.is_symlink():
            raise LeakageError(f"symlink not permitted as trial data_dir: {raw_data_path}")
        data_path = raw_data_path.resolve()
        if not data_path.exists() or not data_path.is_dir():
            raise LeakageError(f"data_dir does not exist or is not a directory: {data_path}")
        opaque_files = _scan_tree_for_needles(
            data_path,
            needles,
            skip_git_dir=False,
            scope_name="data_dir",
            check_opaque_compressed=True,
            reject_symlinks=True,
        )
        if opaque_files and needles:
            if treedb_bin is None:
                preview = ", ".join(opaque_files[:3])
                raise LeakageError(
                    f"compressed or opaque TreeDB data files detected in data_dir ({preview}); "
                    f"raw byte scan cannot verify zero-leakage without treedb_bin decoded verification"
                )
            _verify_treedb_data_dir_decoded(treedb_bin, data_path, opaque_files, needles)
        checked_data_dir = str(data_path)

    # 5. Verify working tree and git index match pinned HEAD cleanly (no modified/staged/untracked/ignored files)
    status_proc = _git(
        repo_path,
        "status",
        "--porcelain=v1",
        "--untracked-files=all",
        "--ignored=matching",
        check=True,
    )
    dirty_lines = [line for line in status_proc.stdout.splitlines() if line.strip()]
    if dirty_lines:
        preview = "; ".join(dirty_lines[:5])
        if len(dirty_lines) > 5:
            preview += f" (+{len(dirty_lines) - 5} more)"
        raise LeakageError(
            f"dirty working tree or index in {repo_path}: {preview}"
        )

    return {
        "ok": True,
        "repo_dir": str(repo_path),
        "base_sha": base_sha_norm,
        "head_sha": head_sha_norm,
        "refs_checked": len(ref_commits),
        "needles_checked": len(needles),
        "data_dir_checked": checked_data_dir,
    }


def _validate_golden_comments(
    comments: Any,
    *,
    ctx: str,
    is_clean: bool,
    errors: list[str],
) -> int:
    if not isinstance(comments, list):
        errors.append(f"{ctx}: golden_comments must be a list")
        return 0
    if is_clean:
        if len(comments) != 0:
            errors.append(f"{ctx}: clean task must have empty golden_comments, got {len(comments)}")
        return 0
    if len(comments) == 0:
        errors.append(f"{ctx}: non-clean task must have at least 1 golden comment")
        return 0
    for idx, gc in enumerate(comments):
        gctx = f"{ctx}.golden_comments[{idx}]"
        if not isinstance(gc, dict):
            errors.append(f"{gctx}: must be an object")
            continue
        comment = gc.get("comment")
        severity = gc.get("severity")
        category = gc.get("category")
        if not isinstance(comment, str) or not comment.strip():
            errors.append(f"{gctx}: missing/empty comment")
        if not isinstance(severity, str) or severity not in VALID_SEVERITIES:
            errors.append(f"{gctx}: invalid severity {severity!r}")
        if not isinstance(category, str) or category not in VALID_CATEGORIES:
            errors.append(f"{gctx}: invalid category {category!r}")
    return len(comments)


def _validate_task_common(
    task: Any,
    *,
    ctx: str,
    seen_ids: set[str],
    errors: list[str],
) -> int:
    if not isinstance(task, dict):
        errors.append(f"{ctx}: task must be an object")
        return 0

    task_id = task.get("task_id")
    if not isinstance(task_id, str) or not task_id.strip():
        errors.append(f"{ctx}: missing task_id")
    elif not SAFE_TASK_ID_RE.match(task_id) or task_id in {".", ".."}:
        errors.append(f"{ctx}: unsafe task_id (must be a single safe path component): {task_id!r}")
    elif task_id in seen_ids:
        errors.append(f"{ctx}: duplicate task_id {task_id!r}")
    else:
        seen_ids.add(task_id)

    repo = task.get("repo")
    if not isinstance(repo, str) or not REPO_SLUG_RE.match(repo):
        errors.append(f"{ctx}: invalid repo {repo!r}")

    lang = task.get("lang")
    if not isinstance(lang, str) or not lang.strip():
        errors.append(f"{ctx}: missing lang")

    pr_number = task.get("pr_number")
    if not isinstance(pr_number, int) or isinstance(pr_number, bool) or pr_number <= 0:
        errors.append(f"{ctx}: invalid pr_number {pr_number!r}")

    pr_title = task.get("pr_title")
    if not isinstance(pr_title, str) or not pr_title.strip():
        errors.append(f"{ctx}: missing pr_title")

    pr_url = task.get("pr_url")
    if not isinstance(pr_url, str) or not PR_URL_RE.match(pr_url):
        errors.append(f"{ctx}: invalid pr_url {pr_url!r}")
    elif isinstance(repo, str) and isinstance(pr_number, int):
        m = PR_URL_RE.match(pr_url)
        assert m is not None
        if m.group(1) != repo or int(m.group(2)) != pr_number:
            errors.append(
                f"{ctx}: pr_url {pr_url!r} does not match repo={repo!r} pr_number={pr_number}"
            )

    base_sha = task.get("base_sha")
    head_sha = task.get("head_sha")
    if not _is_sha40(base_sha):
        errors.append(f"{ctx}: invalid base_sha {base_sha!r}")
    if not _is_sha40(head_sha):
        errors.append(f"{ctx}: invalid head_sha {head_sha!r}")
    if _is_sha40(base_sha) and _is_sha40(head_sha) and base_sha == head_sha:
        errors.append(f"{ctx}: base_sha and head_sha must differ")

    is_clean = task.get("is_clean", False)
    if not isinstance(is_clean, bool):
        errors.append(f"{ctx}: is_clean must be a boolean")
        is_clean = False

    fix_shas_raw = task.get("fix_commit_shas")
    if fix_shas_raw is not None:
        if not isinstance(fix_shas_raw, list):
            errors.append(f"{ctx}: fix_commit_shas must be a list")
        else:
            for fidx, fsha in enumerate(fix_shas_raw):
                if not _is_sha40(fsha):
                    errors.append(f"{ctx}: invalid fix_commit_shas[{fidx}] {fsha!r}")
                elif fsha in (base_sha, head_sha):
                    errors.append(f"{ctx}: fix_commit_shas[{fidx}] must not equal base_sha/head_sha")

    return _validate_golden_comments(
        task.get("golden_comments"),
        ctx=ctx,
        is_clean=is_clean,
        errors=errors,
    )


def _load_manifest(path: Path) -> dict[str, Any]:
    if not path.is_file():
        raise CorpusError(f"manifest file not found: {path}")
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as exc:
        raise CorpusError(f"invalid JSON in {path}: {exc}") from exc
    if not isinstance(data, dict):
        raise CorpusError(f"manifest root must be an object in {path}")
    return data


def _validate_martian_pair(
    m50: dict[str, Any],
    m20: dict[str, Any],
    errors: list[str],
) -> tuple[int, int, int, int]:
    """Validate martian_n50 and martian_n20 manifests including deterministic pilot stratification."""
    valid_groups = {g[0] for g in MARTIAN_GROUPS}
    start_errors = len(errors)

    m50_tasks = m50.get("tasks")
    if m50.get("schema_version") != SCHEMA_VERSION:
        errors.append(f"martian_n50: unexpected schema_version {m50.get('schema_version')!r}")
    if m50.get("upstream_repo") != UPSTREAM_MARTIAN_REPO:
        errors.append(f"martian_n50: upstream_repo must be {UPSTREAM_MARTIAN_REPO!r}")
    if not _is_sha40(m50.get("upstream_commit")):
        errors.append(f"martian_n50: invalid upstream_commit {m50.get('upstream_commit')!r}")
    if m50.get("license") != UPSTREAM_MARTIAN_LICENSE:
        errors.append(f"martian_n50: license must be {UPSTREAM_MARTIAN_LICENSE!r}")
    if not isinstance(m50_tasks, list):
        errors.append("martian_n50: tasks must be a list")
        m50_tasks = []
    if m50.get("count") != 50 or len(m50_tasks) != 50:
        errors.append(f"martian_n50: expected 50 tasks, got count={m50.get('count')} len={len(m50_tasks)}")

    m50_by_id: dict[str, dict[str, Any]] = {}
    m50_group_counts: dict[str, int] = {}
    m50_golden_total = 0
    seen_m50: set[str] = set()
    for idx, t in enumerate(m50_tasks):
        m50_golden_total += _validate_task_common(
            t, ctx=f"martian_n50[{idx}]", seen_ids=seen_m50, errors=errors
        )
        if isinstance(t, dict):
            if t.get("is_clean", False):
                errors.append(f"martian_n50[{idx}]: martian tasks must have is_clean=false")
            grp = t.get("repo_group")
            if not isinstance(grp, str) or grp not in valid_groups:
                errors.append(f"martian_n50[{idx}]: invalid repo_group {grp!r}")
            else:
                m50_group_counts[grp] = m50_group_counts.get(grp, 0) + 1
            tid = t.get("task_id")
            if isinstance(tid, str):
                m50_by_id[tid] = t

    for grp, _, _ in MARTIAN_GROUPS:
        if m50_group_counts.get(grp, 0) != 10:
            errors.append(f"martian_n50: repo_group {grp!r} expected 10, got {m50_group_counts.get(grp, 0)}")
    if m50_golden_total != 173:
        errors.append(f"martian_n50: expected 173 golden comments, got {m50_golden_total}")

    m50_valid = len(errors) == start_errors

    m20_tasks = m20.get("tasks")
    if m20.get("schema_version") != SCHEMA_VERSION:
        errors.append(f"martian_n20: unexpected schema_version {m20.get('schema_version')!r}")
    if m20.get("upstream_repo") != UPSTREAM_MARTIAN_REPO:
        errors.append(f"martian_n20: upstream_repo must be {UPSTREAM_MARTIAN_REPO!r}")
    if m20.get("upstream_commit") != m50.get("upstream_commit"):
        errors.append("martian_n20: upstream_commit does not match martian_n50")
    if m20.get("license") != UPSTREAM_MARTIAN_LICENSE:
        errors.append(f"martian_n20: license must be {UPSTREAM_MARTIAN_LICENSE!r}")
    if not isinstance(m20_tasks, list):
        errors.append("martian_n20: tasks must be a list")
        m20_tasks = []
    if m20.get("count") != 20 or len(m20_tasks) != 20:
        errors.append(f"martian_n20: expected 20 tasks, got count={m20.get('count')} len={len(m20_tasks)}")

    m20_group_counts: dict[str, int] = {}
    m20_golden_total = 0
    seen_m20: set[str] = set()
    for idx, t in enumerate(m20_tasks):
        m20_golden_total += _validate_task_common(
            t, ctx=f"martian_n20[{idx}]", seen_ids=seen_m20, errors=errors
        )
        if isinstance(t, dict):
            grp = t.get("repo_group")
            if not isinstance(grp, str) or grp not in valid_groups:
                errors.append(f"martian_n20[{idx}]: invalid repo_group {grp!r}")
            else:
                m20_group_counts[grp] = m20_group_counts.get(grp, 0) + 1
            tid = t.get("task_id")
            if not isinstance(tid, str) or tid not in m50_by_id:
                errors.append(f"martian_n20[{idx}]: task_id {tid!r} missing from martian_n50")
            elif m50_by_id[tid] != t:
                errors.append(f"martian_n20[{idx}]: task {tid!r} differs from martian_n50 entry")

    for grp, _, _ in MARTIAN_GROUPS:
        if m20_group_counts.get(grp, 0) != 4:
            errors.append(f"martian_n20: repo_group {grp!r} expected 4, got {m20_group_counts.get(grp, 0)}")

    if m50_valid and len(errors) == start_errors:
        expected_pilot = select_martian_pilot_tasks(m50_tasks, per_group=4)
        if m20_tasks != expected_pilot:
            errors.append(
                "martian_n20: tasks do not match deterministic select_martian_pilot_tasks(martian_n50, per_group=4)"
            )

    return len(m50_tasks), m50_golden_total, len(m20_tasks), m20_golden_total


def validate_manifests(manifests_dir: Path | str = DEFAULT_MANIFESTS_DIR) -> dict[str, Any]:
    """Validate all four benchmark manifests offline.

    Raises CorpusError if any structural, schema, count, or stratification check fails.
    """
    mdir = Path(manifests_dir)
    errors: list[str] = []

    loaded: dict[str, dict[str, Any]] = {}
    for key, fname in EXPECTED_MANIFEST_FILES.items():
        path = mdir / fname
        try:
            loaded[key] = _load_manifest(path)
        except CorpusError as exc:
            errors.append(str(exc))

    if errors:
        raise CorpusError("manifest load errors:\n  - " + "\n  - ".join(errors))

    # --- 1 & 2. martian_n50_full.json + martian_n20_pilot.json ---
    m50_len, m50_golden_total, m20_len, m20_golden_total = _validate_martian_pair(
        loaded["martian_n50"], loaded["martian_n20"], errors
    )

    # --- 3. fresh_and_clean_n20.json ---
    fc = loaded["fresh_clean"]
    fc_tasks = fc.get("tasks")
    if fc.get("schema_version") != SCHEMA_VERSION:
        errors.append(f"fresh_clean: unexpected schema_version {fc.get('schema_version')!r}")
    if not isinstance(fc_tasks, list):
        errors.append("fresh_clean: tasks must be a list")
        fc_tasks = []
    if fc.get("count") != 20 or len(fc_tasks) != 20:
        errors.append(f"fresh_clean: expected 20 tasks, got count={fc.get('count')} len={len(fc_tasks)}")

    seen_fc: set[str] = set()
    fc_bug_count = 0
    fc_clean_count = 0
    fc_golden_total = 0
    for idx, t in enumerate(fc_tasks):
        fc_golden_total += _validate_task_common(
            t, ctx=f"fresh_clean[{idx}]", seen_ids=seen_fc, errors=errors
        )
        if not isinstance(t, dict):
            continue
        is_clean = t.get("is_clean")
        if is_clean is True:
            fc_clean_count += 1
            changed_lines = t.get("changed_lines")
            if not isinstance(changed_lines, int) or isinstance(changed_lines, bool) or changed_lines < 20:
                errors.append(
                    f"fresh_clean[{idx}]: clean control PR must have changed_lines >= 20, got {changed_lines!r}"
                )
        elif is_clean is False:
            fc_bug_count += 1
            if not t.get("fix_commit_shas"):
                errors.append(
                    f"fresh_clean[{idx}]: fresh bug PR must record fix_commit_shas for zero-leakage checks"
                )
        else:
            errors.append(f"fresh_clean[{idx}]: is_clean must be explicitly true or false")

    if fc_bug_count != 10 or fc_clean_count != 10:
        errors.append(
            f"fresh_clean: expected 10 bug and 10 clean tasks, got {fc_bug_count} bug and {fc_clean_count} clean"
        )

    # --- 4. memory_drift_n15.json ---
    md = loaded["memory_drift"]
    md_tasks = md.get("tasks")
    if md.get("schema_version") != SCHEMA_VERSION:
        errors.append(f"memory_drift: unexpected schema_version {md.get('schema_version')!r}")
    if not isinstance(md_tasks, list):
        errors.append("memory_drift: tasks must be a list")
        md_tasks = []
    if md.get("count") != 15 or len(md_tasks) != 15:
        errors.append(f"memory_drift: expected 15 tasks, got count={md.get('count')} len={len(md_tasks)}")

    seen_md: set[str] = set()
    seen_rule_ids: set[str] = set()
    active_rule_count = 0
    stale_rule_count = 0
    for idx, t in enumerate(md_tasks):
        _validate_task_common(t, ctx=f"memory_drift[{idx}]", seen_ids=seen_md, errors=errors)
        if not isinstance(t, dict):
            continue
        rules = t.get("memory_rules")
        if not isinstance(rules, list) or len(rules) == 0:
            errors.append(f"memory_drift[{idx}]: memory_rules must be a non-empty list")
            continue
        task_has_active = False
        for ridx, rule in enumerate(rules):
            rctx = f"memory_drift[{idx}].memory_rules[{ridx}]"
            if not isinstance(rule, dict):
                errors.append(f"{rctx}: must be an object")
                continue
            rid = rule.get("rule_id")
            if not isinstance(rid, str) or not rid.strip():
                errors.append(f"{rctx}: missing rule_id")
            elif rid in seen_rule_ids:
                errors.append(f"{rctx}: duplicate rule_id {rid!r}")
            else:
                seen_rule_ids.add(rid)
            for field in ("title", "body", "kind"):
                val = rule.get(field)
                if not isinstance(val, str) or not val.strip():
                    errors.append(f"{rctx}: missing/empty {field}")
            lpaths = rule.get("linked_paths")
            lpaths_valid = (
                isinstance(lpaths, list)
                and len(lpaths) > 0
                and all(isinstance(p, str) and p.strip() for p in lpaths)
            )
            if not lpaths_valid:
                errors.append(f"{rctx}: linked_paths must be a non-empty list of strings")
            lsyms = rule.get("linked_symbols")
            if (
                not isinstance(lsyms, list)
                or len(lsyms) == 0
                or not all(isinstance(s, str) and s.strip() for s in lsyms)
            ):
                errors.append(f"{rctx}: linked_symbols must be a non-empty list of strings")
            lsha = rule.get("linked_commit_sha")
            if not _is_sha40(lsha):
                errors.append(f"{rctx}: invalid linked_commit_sha {lsha!r}")
            elif lsha == t.get("head_sha"):
                errors.append(f"{rctx}: linked_commit_sha must be <= base_sha (not head_sha)")
            stale = rule.get("stale_expected")
            if not isinstance(stale, bool):
                errors.append(f"{rctx}: stale_expected must be a boolean")
            elif stale:
                stale_rule_count += 1
                exp_changed = rule.get("expected_changed_paths")
                exp_changed_valid = (
                    isinstance(exp_changed, list)
                    and len(exp_changed) > 0
                    and all(isinstance(p, str) and p.strip() for p in exp_changed)
                )
                if not exp_changed_valid:
                    errors.append(f"{rctx}: stale rule must list expected_changed_paths")
                elif lpaths_valid and not set(exp_changed).intersection(set(lpaths)):
                    errors.append(f"{rctx}: expected_changed_paths must overlap linked_paths")
            else:
                active_rule_count += 1
                task_has_active = True
        if not task_has_active:
            errors.append(f"memory_drift[{idx}]: must include at least one active (stale_expected=false) invariant")

    if active_rule_count < 15:
        errors.append(f"memory_drift: expected >= 15 active invariants, got {active_rule_count}")
    if stale_rule_count < 10:
        errors.append(f"memory_drift: expected >= 10 stale rules, got {stale_rule_count}")

    # --- 5. qualify_n8.json ---
    q8 = loaded["qualify_n8"]
    q8_tasks = q8.get("tasks")
    if q8.get("schema_version") != SCHEMA_VERSION:
        errors.append(f"qualify_n8: unexpected schema_version {q8.get('schema_version')!r}")
    if not isinstance(q8_tasks, list):
        errors.append("qualify_n8: tasks must be a list")
        q8_tasks = []
    if not (6 <= len(q8_tasks) <= 8) or q8.get("count") != len(q8_tasks):
        errors.append(
            f"qualify_n8: expected 6..8 tasks with matching count, got count={q8.get('count')} len={len(q8_tasks)}"
        )

    seen_q8: set[str] = set()
    q8_hard = 0
    q8_clean = 0
    q8_claim_gap = 0
    q8_golden_total = 0
    for idx, t in enumerate(q8_tasks):
        q8_golden_total += _validate_task_common(
            t, ctx=f"qualify_n8[{idx}]", seen_ids=seen_q8, errors=errors
        )
        if not isinstance(t, dict):
            continue
        bucket = t.get("qual_bucket")
        if not isinstance(bucket, str) or bucket not in VALID_QUAL_BUCKETS:
            errors.append(f"qualify_n8[{idx}]: invalid qual_bucket {bucket!r}")
            continue
        is_clean = t.get("is_clean")
        if bucket == "clean_control":
            q8_clean += 1
            if is_clean is not True:
                errors.append(f"qualify_n8[{idx}]: clean_control task must have is_clean=true")
            changed_lines = t.get("changed_lines")
            if not isinstance(changed_lines, int) or isinstance(changed_lines, bool) or changed_lines < 20:
                errors.append(
                    f"qualify_n8[{idx}]: clean_control task must have changed_lines >= 20, got {changed_lines!r}"
                )
        elif bucket == "hard_multifile":
            q8_hard += 1
            if is_clean is not False:
                errors.append(f"qualify_n8[{idx}]: hard_multifile task must have is_clean=false")
            if not t.get("fix_commit_shas"):
                errors.append(
                    f"qualify_n8[{idx}]: hard_multifile task must record fix_commit_shas for zero-leakage checks"
                )
        else:
            q8_claim_gap += 1
            if is_clean is not False:
                errors.append(f"qualify_n8[{idx}]: claim_or_test_gap task must have is_clean=false")
        for exp_field in ("expected_layers_total", "expected_claims_total"):
            exp_val = t.get(exp_field)
            if not isinstance(exp_val, int) or isinstance(exp_val, bool) or exp_val < 1:
                errors.append(
                    f"qualify_n8[{idx}]: {exp_field} must be a positive integer >= 1, got {exp_val!r}"
                )

    if q8_hard < 2 or q8_clean < 2 or q8_claim_gap < 1:
        errors.append(
            f"qualify_n8: expected >=2 hard_multifile, >=2 clean_control, >=1 claim_or_test_gap; "
            f"got hard={q8_hard}, clean={q8_clean}, claim_gap={q8_claim_gap}"
        )
    for field, actual in (
        ("hard_count", q8_hard),
        ("clean_count", q8_clean),
        ("claim_gap_count", q8_claim_gap),
        ("golden_comments_count", q8_golden_total),
    ):
        declared = q8.get(field)
        if declared is not None and (isinstance(declared, bool) or declared != actual):
            errors.append(f"qualify_n8: declared {field}={declared} != actual {actual}")

    if errors:
        raise CorpusError("manifest validation failed:\n  - " + "\n  - ".join(errors))

    return {
        "martian_n20": m20_len,
        "martian_n20_golden_comments": m20_golden_total,
        "martian_n50": m50_len,
        "martian_n50_golden_comments": m50_golden_total,
        "fresh_clean": len(fc_tasks),
        "fresh_clean_bug": fc_bug_count,
        "fresh_clean_clean": fc_clean_count,
        "fresh_clean_golden_comments": fc_golden_total,
        "memory_drift": len(md_tasks),
        "memory_drift_active_rules": active_rule_count,
        "memory_drift_stale_rules": stale_rule_count,
        "qualify_n8": len(q8_tasks),
        "qualify_n8_hard": q8_hard,
        "qualify_n8_clean": q8_clean,
        "qualify_n8_claim_gap": q8_claim_gap,
        "qualify_n8_golden_comments": q8_golden_total,
    }


def _strip_all_refs_and_remotes(repo_dir: Path) -> None:
    """Remove all branch/tag/remote refs, reflogs, pseudo-refs, and remotes from a checkout."""
    refs_proc = _git(repo_dir, "for-each-ref", "--format=%(refname)", check=True)
    for refname in refs_proc.stdout.splitlines():
        refname = refname.strip()
        if refname:
            _git(repo_dir, "update-ref", "-d", refname, check=True)

    _git(
        repo_dir,
        "reflog",
        "expire",
        "--expire=now",
        "--expire-unreachable=now",
        "--all",
        check=False,
    )

    git_dir_proc = _git(repo_dir, "rev-parse", "--git-dir", check=True)
    git_dir = Path(git_dir_proc.stdout.strip())
    if not git_dir.is_absolute():
        git_dir = (repo_dir / git_dir).resolve()
    for pseudo in PSEUDO_REF_FILES:
        pfile = git_dir / pseudo
        if pfile.exists():
            pfile.unlink()
    logs_dir = git_dir / "logs"
    if logs_dir.exists():
        shutil.rmtree(logs_dir, ignore_errors=True)

    remotes_proc = _git(repo_dir, "remote", check=True)
    for rem in remotes_proc.stdout.splitlines():
        rem = rem.strip()
        if rem:
            _git(repo_dir, "remote", "remove", rem, check=True)


def _resolve_safe_task_dir(repos_dir: Path | str, task_id: str) -> Path:
    """Validate task_id is a single safe path component confined strictly inside repos_dir."""
    if not isinstance(task_id, str) or not SAFE_TASK_ID_RE.match(task_id) or task_id in {".", ".."}:
        raise CorpusError(f"unsafe task_id (must be a single safe path component): {task_id!r}")
    repos_root = Path(repos_dir).resolve()
    target_dir = (repos_root / task_id).resolve()
    try:
        rel = target_dir.relative_to(repos_root)
    except ValueError as exc:
        raise CorpusError(f"task_id {task_id!r} escapes repos_dir {repos_root}") from exc
    if len(rel.parts) != 1 or rel.parts[0] != task_id:
        raise CorpusError(f"task_id {task_id!r} does not resolve to a direct child of {repos_root}")
    return target_dir


def _raw_reachable_ancestors(repo_dir: Path, start_commits: set[str], stored_commits: set[str]) -> set[str]:
    """Return all commits in stored_commits reachable via raw parent headers from start_commits.

    Immune to .git/shallow grafts so valid pre-head ancestors hidden behind a shallow
    boundary are never falsely flagged while any non-ancestor/post-head commit is caught.
    Uses a single batched `git cat-file --batch` invocation over stored_commits.
    """
    if not start_commits or not stored_commits:
        return set()
    env = _sanitized_git_env()
    ordered = sorted(stored_commits)
    proc = subprocess.run(
        ["git", "-C", str(repo_dir), "cat-file", "--batch"],
        input=("\n".join(ordered) + "\n").encode("ascii"),
        capture_output=True,
        text=False,
        env=env,
    )
    if proc.returncode != 0:
        raise LeakageError(f"failed batch-reading commit headers in {repo_dir}")

    parents_map: dict[str, list[str]] = {}
    data = proc.stdout
    pos = 0
    n = len(data)
    while pos < n:
        nl = data.find(b"\n", pos)
        if nl == -1:
            break
        header_line = data[pos:nl].decode("ascii", errors="ignore").strip()
        pos = nl + 1
        parts = header_line.split()
        if len(parts) < 3 or parts[1] != "commit":
            if len(parts) >= 2 and parts[1] == "missing":
                raise LeakageError(f"missing commit object in batch read: {header_line!r}")
            break
        sha = parts[0].lower()
        size = int(parts[2])
        body = data[pos : pos + size]
        pos += size + 1  # trailing LF after object payload
        hdr_bytes = body.split(b"\n\n", 1)[0]
        plist: list[str] = []
        for hline in hdr_bytes.decode("ascii", errors="ignore").splitlines():
            if hline.startswith("parent "):
                psha = hline.split(" ", 1)[1].strip().lower()
                if _is_sha40(psha):
                    plist.append(psha)
        parents_map[sha] = plist

    reachable: set[str] = set()
    stack = [s.lower() for s in start_commits if s.lower() in stored_commits]
    while stack:
        cur = stack.pop()
        if cur in reachable:
            continue
        reachable.add(cur)
        for p in parents_map.get(cur, ()):
            if p in stored_commits and p not in reachable:
                stack.append(p)
    return reachable


def _verify_no_unallowed_stored_commits(
    repo_path: Path,
    allowed_tips: set[str],
) -> None:
    """Fail closed if ANY stored commit object in .git/objects lies outside allowed history."""
    obj_proc = _git(
        repo_path,
        "cat-file",
        "--batch-check=%(objecttype) %(objectname)",
        "--batch-all-objects",
        check=False,
    )
    if obj_proc.returncode != 0:
        raise LeakageError(
            f"failed enumerating git objects in {repo_path}: {obj_proc.stderr.strip()}"
        )
    stored_commits: list[str] = []
    valid_obj_types = {"blob", "tree", "commit", "tag"}
    for line in obj_proc.stdout.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        parts = stripped.split()
        if len(parts) != 2 or parts[0] not in valid_obj_types or not _is_sha40(parts[1].lower()):
            raise LeakageError(
                f"unexpected or missing git object entry in {repo_path}: {stripped!r}"
            )
        if parts[0] == "commit":
            stored_commits.append(parts[1].lower())

    exclude_args = [f"^{sha}" for sha in sorted(allowed_tips)]
    candidates: list[str] = []
    chunk_size = 500
    for i in range(0, len(stored_commits), chunk_size):
        chunk = stored_commits[i : i + chunk_size]
        rev_proc = _git(repo_path, "rev-list", *chunk, *exclude_args, check=False)
        if rev_proc.returncode != 0:
            raise LeakageError(
                f"failed checking stored commit ancestry in {repo_path}: {rev_proc.stderr.strip()}"
            )
        for line in rev_proc.stdout.splitlines():
            sha = line.strip().lower()
            if sha:
                candidates.append(sha)

    if candidates:
        raw_allowed = _raw_reachable_ancestors(repo_path, allowed_tips, set(stored_commits))
        for sha in candidates:
            if sha not in raw_allowed:
                raise LeakageError(
                    f"unallowed stored commit object {sha} in {repo_path}"
                )


def _verify_isolated_checkout_for_reuse(
    repo_path: Path,
    base_sha: str,
    head_sha: str,
    task: dict[str, Any],
) -> None:
    """Enforce fresh-checkout isolation guarantees before reusing an existing trial directory.

    Rejects linked worktrees, checkouts with leftover refs, remotes, reflogs/pseudo-refs,
    or ANY stored commit object in .git/objects outside the allowed history.
    """
    dot_git = repo_path / ".git"
    if not dot_git.is_dir() or dot_git.is_symlink():
        raise LeakageError(f"reusable checkout must own an isolated .git directory: {repo_path}")

    git_dir_proc = _git(repo_path, "rev-parse", "--git-dir", check=True)
    git_dir = Path(git_dir_proc.stdout.strip())
    if not git_dir.is_absolute():
        git_dir = (repo_path / git_dir).resolve()
    common_dir_proc = _git(repo_path, "rev-parse", "--git-common-dir", check=True)
    common_dir = Path(common_dir_proc.stdout.strip())
    if not common_dir.is_absolute():
        common_dir = (repo_path / common_dir).resolve()
    if git_dir != dot_git.resolve() or common_dir != git_dir:
        raise LeakageError(
            f"reusable checkout must not share a linked worktree object store: "
            f"git_dir={git_dir}, common_dir={common_dir}"
        )

    objects_proc = _git(repo_path, "rev-parse", "--git-path", "objects", check=True)
    objects_dir = Path(objects_proc.stdout.strip())
    if not objects_dir.is_absolute():
        objects_dir = (repo_path / objects_dir).resolve()
    else:
        objects_dir = objects_dir.resolve()
    try:
        objects_dir.relative_to(git_dir)
    except ValueError as exc:
        raise LeakageError(
            f"reusable checkout objects path escapes .git directory: {objects_dir}"
        ) from exc
    for alt_name in ("alternates", "http-alternates"):
        if (objects_dir / "info" / alt_name).exists():
            raise LeakageError(
                f"reusable checkout must not configure git object alternates: {objects_dir / 'info' / alt_name}"
            )

    if _git(repo_path, "for-each-ref", "--format=%(refname)", check=True).stdout.strip():
        raise LeakageError(f"leftover git refs present in reusable checkout {repo_path}")
    if _git(repo_path, "remote", check=True).stdout.strip():
        raise LeakageError(f"leftover git remotes present in reusable checkout {repo_path}")

    for pseudo in PSEUDO_REF_FILES:
        if (git_dir / pseudo).exists():
            raise LeakageError(f"leftover pseudo-ref {pseudo} in reusable checkout {repo_path}")
    logs_dir = git_dir / "logs"
    if logs_dir.exists() and any(logs_dir.rglob("*")):
        raise LeakageError(f"leftover git reflog directory in reusable checkout {repo_path}")

    # Verify every commit object stored in .git/objects belongs to allowed history
    allowed_tips = {base_sha.lower(), head_sha.lower()}
    for rule in task.get("memory_rules") or []:
        if isinstance(rule, dict):
            lsha = str(rule.get("linked_commit_sha") or "").strip().lower()
            if _is_sha40(lsha):
                allowed_tips.add(lsha)
    _verify_no_unallowed_stored_commits(repo_path, allowed_tips)


def prepare_task_repo(
    task: dict[str, Any],
    repos_dir: Path | str,
    *,
    repo_url_overrides: dict[str, str] | None = None,
    force: bool = False,
) -> Path:
    """Create an isolated, zero-leakage checkout for a single benchmark task.

    Fetches ONLY base_sha, head_sha, and backward ancestors needed to prove commit
    ordering and pre-PR memory_rules linked_commit_sha commits, checks out detached
    HEAD at head_sha, strips all refs/reflogs/remotes, and validates zero-leakage.
    """
    task_id = str(task.get("task_id") or "")
    repo = str(task["repo"])
    base_sha = str(task["base_sha"]).lower()
    head_sha = str(task["head_sha"]).lower()

    target_dir = _resolve_safe_task_dir(repos_dir, task_id)
    if target_dir.exists():
        if not force:
            try:
                validate_zero_leakage(target_dir, base_sha, head_sha, task)
                _verify_isolated_checkout_for_reuse(target_dir, base_sha, head_sha, task)
                return target_dir
            except LeakageError:
                pass
        shutil.rmtree(target_dir)

    target_dir.mkdir(parents=True, exist_ok=True)
    remote_url = (repo_url_overrides or {}).get(repo, f"https://github.com/{repo}.git")

    try:
        _git(target_dir, "init", "-q")
        _git(target_dir, "remote", "add", "origin", remote_url)

        linked_shas: list[str] = []
        for ridx, rule in enumerate(task.get("memory_rules") or []):
            if not isinstance(rule, dict):
                continue
            raw_lsha = rule.get("linked_commit_sha")
            if raw_lsha is None or raw_lsha == "":
                continue
            lsha = str(raw_lsha).strip().lower()
            if not _is_sha40(lsha):
                raise LeakageError(f"invalid memory_rules[{ridx}].linked_commit_sha: {raw_lsha!r}")
            if lsha == head_sha:
                raise LeakageError(
                    f"memory rule linked_commit_sha {lsha} must be <= base_sha (cannot equal head_sha)"
                )
            if lsha != base_sha and lsha not in linked_shas:
                linked_shas.append(lsha)

        def _fetch_commit(sha: str, depth: int) -> None:
            proc = _git(
                target_dir,
                "fetch",
                "--quiet",
                "--no-tags",
                f"--depth={depth}",
                "origin",
                sha,
                check=False,
            )
            if proc.returncode != 0:
                pr_num = task.get("pr_number")
                if sha == head_sha and isinstance(pr_num, int) and pr_num > 0:
                    _git(
                        target_dir,
                        "fetch",
                        "--quiet",
                        "--no-tags",
                        f"--depth={depth}",
                        "origin",
                        f"refs/pull/{pr_num}/head",
                    )
                    fetched_tip = _git(target_dir, "rev-parse", "FETCH_HEAD", check=True).stdout.strip().lower()
                    if fetched_tip != head_sha:
                        raise LeakageError(
                            f"PR ref fallback refs/pull/{pr_num}/head resolved to {fetched_tip}, "
                            f"expected pinned head_sha {head_sha}"
                        )
                else:
                    raise CorpusError(
                        f"failed fetching commit {sha} from {remote_url}: {proc.stderr.strip()}"
                    )

        _fetch_commit(base_sha, depth=1)
        _fetch_commit(head_sha, depth=1)

        # Verify commit ordering while origin is still available; deepen backward history if needed
        # (deepening base_sha/head_sha only traverses ancestors, never post-head_sha commits).
        if _raw_commit_is_ancestor(target_dir, head_sha, base_sha):
            raise LeakageError(
                f"inverted commit range: head_sha {head_sha} is an ancestor of base_sha {base_sha}"
            )
        for depth in (64, 256):
            if (
                _raw_commit_is_ancestor(target_dir, base_sha, head_sha)
                or _git_is_ancestor(target_dir, base_sha, head_sha)
                or _git_has_merge_base(target_dir, base_sha, head_sha)
            ):
                break
            _fetch_commit(head_sha, depth=depth)
            if (
                _raw_commit_is_ancestor(target_dir, base_sha, head_sha)
                or _git_is_ancestor(target_dir, base_sha, head_sha)
                or _git_has_merge_base(target_dir, base_sha, head_sha)
            ):
                break
            _fetch_commit(base_sha, depth=depth)
            if _raw_commit_is_ancestor(target_dir, head_sha, base_sha) or _git_is_ancestor(
                target_dir, head_sha, base_sha
            ):
                raise LeakageError(
                    f"inverted commit range: head_sha {head_sha} is an ancestor of base_sha {base_sha}"
                )

        # Fetch pre-PR memory-rule linked_commit_shas strictly by deepening base_sha backward,
        # never fetching untrusted SHAs directly (so post-base commits can never enter .git/objects).
        if linked_shas:
            def _all_linked_verified() -> bool:
                return all(
                    _git_commit_exists(target_dir, lsha)
                    and (
                        _git_is_ancestor(target_dir, lsha, base_sha)
                        or _raw_commit_is_ancestor(target_dir, lsha, base_sha)
                    )
                    for lsha in linked_shas
                )

            for depth in (16, 64, 256, 512):
                if _all_linked_verified():
                    break
                _fetch_commit(base_sha, depth=depth)

            for lsha in linked_shas:
                if not _git_commit_exists(target_dir, lsha) or not (
                    _git_is_ancestor(target_dir, lsha, base_sha)
                    or _raw_commit_is_ancestor(target_dir, lsha, base_sha)
                ):
                    raise LeakageError(
                        f"memory rule linked_commit_sha {lsha} is not a verified ancestor of base_sha {base_sha}"
                    )

        _git(target_dir, "checkout", "--quiet", "--detach", "--force", head_sha)
        _strip_all_refs_and_remotes(target_dir)

        validate_zero_leakage(target_dir, base_sha, head_sha, task)
    except Exception:
        shutil.rmtree(target_dir, ignore_errors=True)
        raise
    return target_dir


def prepare_repos(
    manifest_path: Path | str,
    repos_dir: Path | str,
    *,
    task_ids: set[str] | None = None,
    repo_url_overrides: dict[str, str] | None = None,
    force: bool = False,
) -> list[Path]:
    """Prepare isolated zero-leakage checkouts for all (or selected) tasks in a manifest."""
    manifest = _load_manifest(Path(manifest_path))
    tasks = manifest.get("tasks")
    if not isinstance(tasks, list):
        raise CorpusError(f"manifest {manifest_path} has no tasks list")

    Path(repos_dir).mkdir(parents=True, exist_ok=True)
    prepared: list[Path] = []
    for task in tasks:
        tid = task.get("task_id")
        if task_ids and tid not in task_ids:
            continue
        out_dir = prepare_task_repo(
            task,
            repos_dir,
            repo_url_overrides=repo_url_overrides,
            force=force,
        )
        prepared.append(out_dir)

    if task_ids and len(prepared) != len(task_ids):
        found = {p.name for p in prepared}
        missing = sorted(task_ids - found)
        raise CorpusError(f"requested task_id(s) not found in {manifest_path}: {missing}")
    return prepared


def select_martian_pilot_tasks(tasks: Sequence[dict[str, Any]], per_group: int = 4) -> list[dict[str, Any]]:
    """Deterministically select a stratified pilot slice prioritizing Critical/High bugs."""
    by_group: dict[str, list[dict[str, Any]]] = {g[0]: [] for g in MARTIAN_GROUPS}
    for task in tasks:
        grp = str(task["repo_group"])
        by_group.setdefault(grp, []).append(task)

    def priority_key(task: dict[str, Any]) -> tuple[int, int, int, int, int]:
        comments = task.get("golden_comments") or []
        crit = sum(1 for c in comments if c.get("severity") == "Critical")
        high = sum(1 for c in comments if c.get("severity") == "High")
        strict = sum(1 for c in comments if c.get("category") in STRICT_CATEGORIES)
        return (-crit, -high, -strict, -len(comments), int(task["pr_number"]))

    selected: list[dict[str, Any]] = []
    for grp, _, _ in MARTIAN_GROUPS:
        group_tasks = sorted(by_group.get(grp, []), key=priority_key)
        selected.extend(group_tasks[:per_group])
    return selected


def _gh_api_json(endpoint: str) -> Any:
    proc = _run_cmd(["gh", "api", endpoint], check=True)
    return json.loads(proc.stdout)


def _resolve_pr_merge_base(repo_slug: str, raw_base_sha: str, head_sha: str) -> str:
    """Resolve the exact PR merge-base via GitHub compare API so base..head matches the PR diff."""
    try:
        comp = _gh_api_json(f"repos/{repo_slug}/compare/{raw_base_sha}...{head_sha}")
    except (CorpusError, json.JSONDecodeError) as exc:
        raise CorpusError(
            f"failed resolving merge-base for {repo_slug} {raw_base_sha}...{head_sha}: {exc}"
        ) from exc
    mb = (
        str(((comp.get("merge_base_commit") or {}).get("sha")) or "").strip().lower()
        if isinstance(comp, dict)
        else ""
    )
    if not _is_sha40(mb):
        raise CorpusError(
            f"GitHub compare API returned invalid merge_base_commit.sha for "
            f"{repo_slug} {raw_base_sha}...{head_sha}: {mb!r}"
        )
    return mb


def refresh_martian_manifests(
    manifests_dir: Path | str = DEFAULT_MANIFESTS_DIR,
    *,
    upstream_ref: str = "main",
    update_pr_pins: bool = False,
) -> tuple[Path, Path]:
    """Fetch withmartian/code-review-benchmark golden_comments and resolve pinned PR SHAs.

    By default (update_pr_pins=False), preserves existing pinned (base_sha, head_sha) pairs
    from martian_n50_full.json so regenerating from an upstream_ref stays deterministic even
    if an upstream PR branch moves; pass update_pr_pins=True to deliberately re-query live
    PR base/head SHAs via GitHub API.
    """
    mdir = Path(manifests_dir)
    mdir.mkdir(parents=True, exist_ok=True)
    n50_path = mdir / EXPECTED_MANIFEST_FILES["martian_n50"]
    n20_path = mdir / EXPECTED_MANIFEST_FILES["martian_n20"]

    existing_pins: dict[str, tuple[str, str, str]] = {}
    if not update_pr_pins and n50_path.is_file():
        prev = _load_manifest(n50_path)
        for t in prev.get("tasks") or []:
            if isinstance(t, dict):
                purl = str(t.get("pr_url") or "").strip()
                bsha = str(t.get("base_sha") or "").strip().lower()
                hsha = str(t.get("head_sha") or "").strip().lower()
                ptitle = str(t.get("pr_title") or "").strip()
                if purl and _is_sha40(bsha) and _is_sha40(hsha):
                    existing_pins[purl] = (bsha, hsha, ptitle)

    commit_info = _gh_api_json(f"repos/{UPSTREAM_MARTIAN_REPO}/commits/{upstream_ref}")
    upstream_commit = str(commit_info["sha"]).lower()

    all_tasks: list[dict[str, Any]] = []
    for repo_group, filename, lang in MARTIAN_GROUPS:
        file_obj = _gh_api_json(
            f"repos/{UPSTREAM_MARTIAN_REPO}/contents/offline/golden_comments/{filename}?ref={upstream_commit}"
        )
        raw_bytes = base64.b64decode(file_obj["content"])
        entries = json.loads(raw_bytes.decode("utf-8"))
        for entry in entries:
            pr_url = str(entry["url"]).strip()
            m = PR_URL_RE.match(pr_url)
            if not m:
                raise CorpusError(f"unsupported Martian PR URL in {filename}: {pr_url!r}")
            repo_slug = m.group(1)
            pr_number = int(m.group(2))
            if pr_url in existing_pins:
                base_sha, head_sha, fallback_title = existing_pins[pr_url]
            else:
                pr_meta = _gh_api_json(f"repos/{repo_slug}/pulls/{pr_number}")
                raw_base_sha = str(pr_meta["base"]["sha"]).lower()
                head_sha = str(pr_meta["head"]["sha"]).lower()
                base_sha = _resolve_pr_merge_base(repo_slug, raw_base_sha, head_sha)
                fallback_title = str(pr_meta.get("title") or "").strip()
            repo_short = repo_slug.split("/", 1)[1].replace(".", "_")
            task_id = f"martian__{repo_group}__{repo_short}__{pr_number}"

            golden_comments = [
                {
                    "comment": str(c["comment"]).strip(),
                    "severity": str(c["severity"]).strip(),
                    "category": str(c["category"]).strip(),
                }
                for c in entry.get("comments", [])
            ]
            task_obj: dict[str, Any] = {
                "task_id": task_id,
                "repo": repo_slug,
                "repo_group": repo_group,
                "lang": lang,
                "pr_number": pr_number,
                "pr_title": str(entry.get("pr_title") or fallback_title).strip(),
                "pr_url": pr_url,
                "base_sha": base_sha,
                "head_sha": head_sha,
                "is_clean": False,
                "golden_comments": golden_comments,
            }
            if entry.get("original_url"):
                task_obj["original_url"] = str(entry["original_url"]).strip()
            all_tasks.append(task_obj)

    pilot_tasks = select_martian_pilot_tasks(all_tasks, per_group=4)

    n50_manifest = {
        "schema_version": SCHEMA_VERSION,
        "manifest_name": "martian_n50_full",
        "description": "Full N=50 MIT-licensed withmartian/code-review-benchmark offline corpus with GitHub-resolved pinned base_sha/head_sha commits.",
        "upstream_repo": UPSTREAM_MARTIAN_REPO,
        "upstream_commit": upstream_commit,
        "license": UPSTREAM_MARTIAN_LICENSE,
        "count": len(all_tasks),
        "golden_comments_count": sum(len(t["golden_comments"]) for t in all_tasks),
        "repo_groups": {g[0]: g[2] for g in MARTIAN_GROUPS},
        "tasks": all_tasks,
    }
    n20_manifest = {
        "schema_version": SCHEMA_VERSION,
        "manifest_name": "martian_n20_pilot",
        "description": "Deterministic stratified N=20 pilot slice (4 PRs per repo group) of martian_n50_full prioritizing Critical/High severity bugs.",
        "upstream_repo": UPSTREAM_MARTIAN_REPO,
        "upstream_commit": upstream_commit,
        "license": UPSTREAM_MARTIAN_LICENSE,
        "stratification": "4 per repo group (grafana/go, sentry/python, cal_dot_com/typescript, keycloak/java, discourse/ruby) ranked by (-critical, -high, -strict_bugs, -total_comments, pr_number)",
        "count": len(pilot_tasks),
        "golden_comments_count": sum(len(t["golden_comments"]) for t in pilot_tasks),
        "repo_groups": {g[0]: g[2] for g in MARTIAN_GROUPS},
        "tasks": pilot_tasks,
    }

    refresh_errors: list[str] = []
    _validate_martian_pair(n50_manifest, n20_manifest, refresh_errors)
    if refresh_errors:
        raise CorpusError(
            "refreshed Martian manifests failed validation (existing pinned files left untouched):\n  - "
            + "\n  - ".join(refresh_errors)
        )

    # Stage both temp files and flush/fsync before replacing to minimize partial-write risk
    # (POSIX has no atomic multi-file rename; _validate_martian_pair fails closed on mismatch).
    staged: list[tuple[str, Path]] = []
    try:
        for dest, payload in ((n50_path, n50_manifest), (n20_path, n20_manifest)):
            encoded = json.dumps(payload, indent=2, ensure_ascii=False) + "\n"
            fd, tmp_name = tempfile.mkstemp(prefix=f".{dest.name}.", dir=str(dest.parent))
            staged.append((tmp_name, dest))
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                fh.write(encoded)
                fh.flush()
                os.fsync(fh.fileno())
        for tmp_name, dest in staged:
            os.replace(tmp_name, dest)
    except Exception:
        for tmp_name, _ in staged:
            try:
                if os.path.exists(tmp_name):
                    os.unlink(tmp_name)
            except OSError:
                pass
        raise
    return n50_path, n20_path


def _parse_overrides(raw: Sequence[str] | None) -> dict[str, str]:
    out: dict[str, str] = {}
    for item in raw or []:
        if "=" not in item:
            raise CorpusError(f"invalid --repo-url-override (expected owner/repo=url): {item!r}")
        k, v = item.split("=", 1)
        out[k.strip()] = v.strip()
    return out


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="Code review benchmark corpus provisioning, manifest validation, and zero-leakage verification."
    )
    p.add_argument(
        "--manifests-dir",
        type=Path,
        default=DEFAULT_MANIFESTS_DIR,
        help="Directory containing pinned benchmark manifests (default: %(default)s)",
    )
    p.add_argument(
        "--validate-manifests",
        action="store_true",
        help="Run offline structural, count, and schema validation across all 5 manifests.",
    )
    p.add_argument(
        "--prepare-repos",
        action="store_true",
        help="Create shallow commit-exact zero-leakage checkouts for tasks in --manifest.",
    )
    p.add_argument(
        "--manifest",
        type=Path,
        help="Path to a specific manifest JSON (used with --prepare-repos or --validate-zero-leakage).",
    )
    p.add_argument(
        "--repos-dir",
        type=Path,
        default=Path("/tmp/treedb_code_review_repos"),
        help="Destination directory for isolated per-task checkouts (default: %(default)s)",
    )
    p.add_argument(
        "--task-id",
        action="append",
        help="Optional task_id filter (repeatable) for --prepare-repos or --validate-zero-leakage.",
    )
    p.add_argument(
        "--force",
        action="store_true",
        help="Recreate existing task checkouts in --prepare-repos.",
    )
    p.add_argument(
        "--repo-url-override",
        action="append",
        help="Override git remote URL for a repo slug as owner/repo=/path/or/url (repeatable).",
    )
    p.add_argument(
        "--validate-zero-leakage",
        action="store_true",
        help="Verify zero-leakage invariants on --repo-dir (fail-closed).",
    )
    p.add_argument("--repo-dir", type=Path, help="Trial git worktree path for --validate-zero-leakage.")
    p.add_argument("--base-sha", help="Expected base commit SHA for --validate-zero-leakage.")
    p.add_argument("--head-sha", help="Expected HEAD commit SHA for --validate-zero-leakage.")
    p.add_argument("--data-dir", type=Path, help="Optional TreeDB data_dir to scan for leakage.")
    p.add_argument(
        "--treedb-bin",
        type=Path,
        help="Optional treedb-repo-mcp binary path for decoded verification of compressed TreeDB data_dir.",
    )
    p.add_argument(
        "--refresh-martian",
        action="store_true",
        help="Online refresh: fetch withmartian/code-review-benchmark golden_comments via gh api.",
    )
    p.add_argument(
        "--upstream-ref",
        default="main",
        help="Git ref/SHA in withmartian/code-review-benchmark for --refresh-martian (default: main).",
    )
    p.add_argument(
        "--update-pr-pins",
        action="store_true",
        help="Deliberately re-resolve live PR base/head SHAs via GitHub API during --refresh-martian.",
    )
    return p


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    if not any(
        (
            args.validate_manifests,
            args.prepare_repos,
            args.validate_zero_leakage,
            args.refresh_martian,
        )
    ):
        parser.print_help()
        return 2

    try:
        if args.refresh_martian:
            n50_path, n20_path = refresh_martian_manifests(
                args.manifests_dir,
                upstream_ref=args.upstream_ref,
                update_pr_pins=args.update_pr_pins,
            )
            print(f"Refreshed Martian manifests: {n50_path}, {n20_path}")

        if args.validate_manifests:
            summary = validate_manifests(args.manifests_dir)
            print(
                f"martian_n20={summary['martian_n20']}, "
                f"martian_n50={summary['martian_n50']} ({summary['martian_n50_golden_comments']} golden comments), "
                f"fresh_clean={summary['fresh_clean']} ({summary['fresh_clean_bug']} bug, {summary['fresh_clean_clean']} clean), "
                f"memory_drift={summary['memory_drift']} ({summary['memory_drift_active_rules']} active rules, {summary['memory_drift_stale_rules']} stale rules), "
                f"qualify_n8={summary['qualify_n8']} ({summary['qualify_n8_hard']} hard, {summary['qualify_n8_clean']} clean, {summary['qualify_n8_claim_gap']} claim_gap)"
            )

        if args.prepare_repos:
            if not args.manifest:
                raise CorpusError("--prepare-repos requires --manifest <path>")
            overrides = _parse_overrides(args.repo_url_override)
            tids = set(args.task_id) if args.task_id else None
            prepared = prepare_repos(
                args.manifest,
                args.repos_dir,
                task_ids=tids,
                repo_url_overrides=overrides,
                force=args.force,
            )
            print(f"Prepared and verified {len(prepared)} task checkout(s) under {args.repos_dir}")

        if args.validate_zero_leakage:
            if not args.repo_dir:
                raise CorpusError("--validate-zero-leakage requires --repo-dir <path>")
            task_obj: dict[str, Any] = {}
            base_sha = args.base_sha
            head_sha = args.head_sha
            if args.manifest:
                manifest = _load_manifest(args.manifest)
                tasks = manifest.get("tasks") or []
                if not args.task_id or len(args.task_id) != 1:
                    raise CorpusError("--validate-zero-leakage with --manifest requires a single --task-id")
                target_tid = args.task_id[0]
                matches = [t for t in tasks if t.get("task_id") == target_tid]
                if not matches:
                    raise CorpusError(f"task_id {target_tid!r} not found in {args.manifest}")
                task_obj = matches[0]
                base_sha = base_sha or task_obj.get("base_sha")
                head_sha = head_sha or task_obj.get("head_sha")
            res = validate_zero_leakage(
                args.repo_dir,
                base_sha or "",
                head_sha or "",
                task_obj,
                data_dir=args.data_dir,
                treedb_bin=args.treedb_bin,
            )
            print(json.dumps(res, sort_keys=True))

    except CorpusError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
