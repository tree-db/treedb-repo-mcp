#!/usr/bin/env python3
"""Deterministic PR-Review Systems Benchmark for treedb-repo-mcp (Wave 1B, #430).

Measures zero-variance infrastructure metrics for agentic PR code review:
  1. Zero-reindex PR overlay latency (p50 / p95 ms) at ref=<head_sha> vs.
     naive full re-index and git grep + full-file reads.
  2. Review context token-diet: exact UTF-8 wire payload bytes & ceil(bytes/4)
     tokens for TreeDB targeted review context vs. naive diff + grep + full-file
     caller reads.
  3. Concurrent multi-PR stress: N concurrent PR head SHAs queried simultaneously
     against a single persistent daemon (steady/peak RSS, drift==false rate, p50/p95).

Auto-detects whether the target treedb-repo-mcp server exposes `review_context`
in `tools/list` so the exact same harness benchmarks both pre-Wave-3 and
post-Wave-3 servers cleanly.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import math
import os
import platform
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any


def est_tokens(byte_len: int) -> int:
    return (byte_len + 3) // 4


def percentile(values: list[float], pct: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    idx = (len(xs) - 1) * (pct / 100.0)
    lo = math.floor(idx)
    hi = math.ceil(idx)
    if lo == hi:
        return round(xs[lo], 3)
    frac = idx - lo
    return round(xs[lo] * (1.0 - frac) + xs[hi] * frac, 3)


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def sample_rss_mib(pid: int) -> dict[str, float]:
    """Read current and peak RSS (MiB) for a running process on Linux or macOS."""
    if pid <= 0:
        return {"rss_mib": 0.0, "peak_rss_mib": 0.0}
    if platform.system() == "Linux":
        status_path = Path(f"/proc/{pid}/status")
        if status_path.exists():
            rss_kb = 0.0
            hwm_kb = 0.0
            for line in status_path.read_text(encoding="utf-8", errors="replace").splitlines():
                if line.startswith("VmRSS:"):
                    parts = line.split()
                    if len(parts) >= 2:
                        rss_kb = float(parts[1])
                elif line.startswith("VmHWM:"):
                    parts = line.split()
                    if len(parts) >= 2:
                        hwm_kb = float(parts[1])
            return {
                "rss_mib": round(rss_kb / 1024.0, 2),
                "peak_rss_mib": round(max(hwm_kb, rss_kb) / 1024.0, 2),
                "peak_is_hwm": True,
            }
    try:
        out = subprocess.check_output(
            ["ps", "-o", "rss=", "-p", str(pid)],
            stderr=subprocess.DEVNULL,
            text=True,
        ).strip()
        rss_kb = float(out) if out else 0.0
        mib = round(rss_kb / 1024.0, 2)
        return {"rss_mib": mib, "peak_rss_mib": mib, "peak_is_hwm": False}
    except Exception:
        return {"rss_mib": 0.0, "peak_rss_mib": 0.0, "peak_is_hwm": False}


def run_git(repo_dir: Path, *args: str, check: bool = True) -> str:
    proc = subprocess.run(
        ["git", "-C", str(repo_dir), *args],
        capture_output=True,
        text=True,
        check=check,
    )
    return proc.stdout


def extract_diff_changed_files(repo_dir: Path, base_sha: str, head_sha: str) -> list[str]:
    """Return exact changed file paths without Git octal quoting."""
    raw = run_git(
        repo_dir,
        "-c",
        "core.quotepath=false",
        "diff",
        "--name-only",
        "-z",
        f"{base_sha}..{head_sha}",
    )
    return [p for p in raw.split("\x00") if p]


def extract_diff_deleted_files(repo_dir: Path, base_sha: str, head_sha: str) -> list[str]:
    """Return paths deleted between base_sha and head_sha without Git octal quoting."""
    raw = run_git(
        repo_dir,
        "-c",
        "core.quotepath=false",
        "diff",
        "--diff-filter=D",
        "--name-only",
        "-z",
        f"{base_sha}..{head_sha}",
    )
    return [p for p in raw.split("\x00") if p]


def extract_diff_changed_files_and_hunks(
    repo_dir: Path, base_sha: str, head_sha: str
) -> tuple[list[str], dict[str, list[tuple[int, int]]]]:
    names = extract_diff_changed_files(repo_dir, base_sha, head_sha)
    diff_u0 = run_git(
        repo_dir,
        "-c",
        "core.quotepath=false",
        "diff",
        "-U0",
        "--no-ext-diff",
        f"{base_sha}..{head_sha}",
    )
    hunks: dict[str, list[tuple[int, int]]] = {}
    cur_file: str | None = None
    hunk_re = re.compile(r"\+(\d+)(?:,(\d+))?")
    for line in diff_u0.splitlines():
        if line.startswith("+++ b/"):
            # Git appends a trailing tab to patch filenames containing spaces.
            cur_file = line[6:].rstrip("\t")
        elif line.startswith('+++ "b/'):
            # Fallback unquoting if a filename contains control chars/escapes.
            cur_file = line[7:].rstrip("\t").rstrip('"')
        elif line.startswith("+++ /dev/null"):
            cur_file = None
        elif cur_file and line.startswith("@@ "):
            m = hunk_re.search(line)
            if m:
                start = int(m.group(1))
                count = int(m.group(2)) if m.group(2) is not None else 1
                if count > 0:
                    hunks.setdefault(cur_file, []).append((start, start + count - 1))
                else:
                    # Pure deletion hunk (+start,0): anchor at the adjacent line so
                    # enclosing functions still overlap the edit.
                    anchor = max(1, start)
                    hunks.setdefault(cur_file, []).append((anchor, anchor))
    return names, hunks


class MCPClient:
    """Minimal Streamable HTTP JSON-RPC client for treedb-repo-mcp."""

    def __init__(self, url: str, profile: str = "", timeout_s: float = 30.0):
        self.url = url
        self.profile = profile
        self.timeout_s = timeout_s
        self._req_id = 0

    def _headers(self) -> dict[str, str]:
        hdrs = {
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if self.profile:
            hdrs["X-TreeDB-Profile"] = self.profile
        return hdrs

    def rpc(self, method: str, params: dict[str, Any]) -> tuple[dict[str, Any], int]:
        self._req_id += 1
        body = json.dumps(
            {"jsonrpc": "2.0", "id": self._req_id, "method": method, "params": params}
        ).encode("utf-8")
        req = urllib.request.Request(self.url, data=body, headers=self._headers())
        with urllib.request.urlopen(req, timeout=self.timeout_s) as resp:
            raw = resp.read()
        payload = json.loads(raw.decode("utf-8"))
        if "error" in payload and payload["error"]:
            raise RuntimeError(f"MCP RPC error ({method}): {payload['error']}")
        return payload.get("result", {}), len(raw)

    def initialize(self) -> dict[str, Any]:
        res, _ = self.rpc(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "treedb-review-systems-bench", "version": "1.0"},
            },
        )
        return res

    def list_tools(self) -> tuple[list[str], int]:
        res, raw_bytes = self.rpc("tools/list", {})
        tools = [str(t.get("name", "")) for t in (res.get("tools") or []) if t.get("name")]
        return tools, raw_bytes

    def call_tool(self, name: str, arguments: dict[str, Any]) -> tuple[dict[str, Any], int]:
        res, raw_http_bytes = self.rpc("tools/call", {"name": name, "arguments": arguments})
        if res.get("isError"):
            text = "\n".join(
                c.get("text", "") for c in (res.get("content") or []) if c.get("type") == "text"
            )
            raise RuntimeError(f"MCP tool {name} returned error: {text}")
        text = "\n".join(
            c.get("text", "") for c in (res.get("content") or []) if c.get("type") == "text"
        )
        return json.loads(text) if text.strip() else {}, raw_http_bytes


class TreeDBDaemon:
    """Manages an isolated treedb-repo-mcp daemon process for deterministic benchmarking."""

    def __init__(self, bin_path: str, repo_dir: Path, data_dir: Path, port: int = 0):
        self.bin_path = bin_path
        self.repo_dir = repo_dir
        self.data_dir = data_dir
        self.port = port or pick_free_port()
        self.url = f"http://127.0.0.1:{self.port}/mcp"
        self.sock_path = str(data_dir / "sysbench.sock")
        self.proc: subprocess.Popen[str] | None = None
        self.stderr_path = data_dir / "daemon.stderr.log"

    def sync_base(self) -> float:
        self.data_dir.mkdir(parents=True, exist_ok=True)
        t0 = time.perf_counter()
        subprocess.run(
            [
                self.bin_path,
                "sync",
                "--repo",
                str(self.repo_dir),
                "--data-dir",
                str(self.data_dir),
                "--no-github",
                "--embed-preset",
                "lexical",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        return (time.perf_counter() - t0) * 1000.0

    def start(self) -> None:
        if os.path.exists(self.sock_path):
            os.unlink(self.sock_path)
        self._stderr_fp = open(self.stderr_path, "w", encoding="utf-8")
        self.proc = subprocess.Popen(
            [
                self.bin_path,
                "daemon",
                "--repo",
                str(self.repo_dir),
                "--data-dir",
                str(self.data_dir),
                "--socket",
                self.sock_path,
                "--http",
                f"127.0.0.1:{self.port}",
                "--no-github",
                "--no-watch",
                "--git-poll",
                "0",
                "--gh-poll",
                "0",
                "--embed-preset",
                "lexical",
                "--skip-initial-sync",
            ],
            stdout=subprocess.DEVNULL,
            stderr=self._stderr_fp,
            text=True,
        )
        client = MCPClient(self.url, timeout_s=5.0)
        deadline = time.monotonic() + 25.0
        last_err: Exception | None = None
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                self._stderr_fp.close()
                err_txt = self.stderr_path.read_text(encoding="utf-8", errors="replace")
                raise RuntimeError(
                    f"treedb-repo-mcp daemon exited ({self.proc.returncode}): {err_txt[-600:]}"
                )
            try:
                client.initialize()
                return
            except Exception as exc:
                last_err = exc
                time.sleep(0.1)
        raise RuntimeError(f"timed out waiting for treedb-repo-mcp daemon on {self.url}: {last_err}")

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        if hasattr(self, "_stderr_fp") and not self._stderr_fp.closed:
            self._stderr_fp.close()

    @property
    def pid(self) -> int:
        return self.proc.pid if self.proc is not None else 0


def verify_snapshot_no_drift(resp: dict[str, Any], expected_sha: str) -> tuple[bool, str]:
    snap = resp.get("snapshot")
    if not isinstance(snap, dict):
        return False, "missing snapshot in commit-pinned response"
    if snap.get("drift") is not False:
        return False, f"expected drift=false, got {snap.get('drift')!r}"
    verified = str(snap.get("verified_commit") or "").strip().lower()
    exp = expected_sha.strip().lower()
    if not verified or not exp:
        return False, f"verified_commit {verified!r} does not match expected {exp!r}"
    if len(exp) == 40:
        if verified != exp:
            return False, f"verified_commit {verified!r} does not match full expected {exp!r}"
    elif len(verified) < len(exp) or not verified.startswith(exp):
        return False, f"verified_commit {verified!r} does not match expected {exp!r}"
    return True, ""


def run_naive_baseline_for_pr(
    repo_dir: Path, base_sha: str, head_sha: str, target_symbols: list[str]
) -> dict[str, Any]:
    """Measure naive git diff + git grep + full-file caller reads at head_sha."""
    t0 = time.perf_counter()
    diff_text = run_git(repo_dir, "-c", "core.quotepath=false", "diff", f"{base_sha}..{head_sha}")
    changed_files = extract_diff_changed_files(repo_dir, base_sha, head_sha)

    total_bytes = len(diff_text.encode("utf-8"))
    files_read: set[str] = set()

    # Read full contents of all changed files at head_sha.
    for path in changed_files:
        proc = subprocess.run(
            ["git", "-C", str(repo_dir), "show", f"{head_sha}:{path}"],
            capture_output=True,
            check=False,
        )
        if proc.returncode == 0:
            total_bytes += len(proc.stdout)
            files_read.add(path)

    # Grep for each changed symbol at head_sha using -z to preserve filenames with colons/non-ASCII.
    grep_matches = 0
    for sym in target_symbols[:6]:
        if not sym:
            continue
        proc = subprocess.run(
            ["git", "-C", str(repo_dir), "-c", "core.quotepath=false", "grep", "-z", "-n", "-F", sym, head_sha],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout:
            total_bytes += len(proc.stdout.encode("utf-8"))
            for line in proc.stdout.splitlines():
                # format with -z: <sha>:<path>\x00<line>\x00<text>
                head_part = line.split("\x00", 1)[0]
                prefix = f"{head_sha}:"
                fpath = head_part[len(prefix):] if head_part.startswith(prefix) else head_part.split(":", 1)[-1]
                if fpath:
                    grep_matches += 1
                    if fpath not in files_read:
                        show = subprocess.run(
                            ["git", "-C", str(repo_dir), "show", f"{head_sha}:{fpath}"],
                            capture_output=True,
                            check=False,
                        )
                        if show.returncode == 0:
                            total_bytes += len(show.stdout)
                            files_read.add(fpath)

    elapsed_ms = (time.perf_counter() - t0) * 1000.0
    return {
        "elapsed_ms": round(elapsed_ms, 3),
        "payload_bytes": total_bytes,
        "est_tokens": est_tokens(total_bytes),
        "files_read": len(files_read),
        "grep_matches": grep_matches,
    }


def _git_fallback_bytes_for_context_errors(
    repo_dir: Path,
    ref_sha: str,
    ctx_resp: dict[str, Any],
    seen_fallbacks: set[tuple[str, str]],
) -> int:
    """When get_file_context omits excluded files (e.g. .json/.lock), add each full-file Git fallback once per (ref, path)."""
    extra = 0
    for fobj in ctx_resp.get("files") or []:
        if not isinstance(fobj, dict) or not fobj.get("error"):
            continue
        p = str(fobj.get("path") or "").strip()
        if not p:
            continue
        key = (ref_sha, p)
        if key in seen_fallbacks:
            continue
        seen_fallbacks.add(key)
        proc = subprocess.run(
            ["git", "-C", str(repo_dir), "show", f"{ref_sha}:{p}"],
            capture_output=True,
            check=False,
        )
        if proc.returncode == 0:
            extra += len(proc.stdout)
    return extra


def run_treedb_review_query(
    client: MCPClient,
    repo_dir: Path,
    base_sha: str,
    head_sha: str,
    use_review_context: bool,
) -> dict[str, Any]:
    """Execute one deterministic PR review context assembly pass over Streamable HTTP MCP."""
    t0 = time.perf_counter()
    total_bytes = 0
    drift_failures = 0
    drift_errors: list[str] = []
    symbols_used: list[str] = []
    untouched_callers: list[str] = []
    memory_pack_verified = True

    if use_review_context:
        resp, nbytes = client.call_tool(
            "review_context",
            {
                "base_ref": base_sha,
                "ref": head_sha,
                "depth": 2,
                "include_tests": True,
                "include_memory": True,
            },
        )
        total_bytes += nbytes
        ok, err = verify_snapshot_no_drift(resp, head_sha)
        if not ok:
            drift_failures += 1
            drift_errors.append(f"review_context: {err}")
        for sym in resp.get("changed_symbols") or []:
            name = sym.get("name") or sym.get("qualified_name")
            if name:
                symbols_used.append(str(name))
        impact = resp.get("impact") or {}
        caller_spans: list[dict[str, Any]] = []
        seen_caller_files: set[str] = set()
        for hit in impact.get("untouched_callers") or []:
            p = hit.get("path")
            ln = int(hit.get("line") or 1)
            if p and p not in seen_caller_files:
                seen_caller_files.add(p)
                untouched_callers.append(p)
                if len(caller_spans) < 6:
                    caller_spans.append(
                        {"path": p, "start_line": max(1, ln - 10), "end_line": ln + 15}
                    )
        if caller_spans:
            ctx_resp, ctx_bytes = client.call_tool(
                "get_file_context", {"paths": caller_spans, "ref": head_sha}
            )
            total_bytes += ctx_bytes
            ok, err = verify_snapshot_no_drift(ctx_resp, head_sha)
            if not ok:
                drift_failures += 1
                drift_errors.append(f"get_file_context: {err}")
    else:
        # Include the PR unified diff in legacy mode so removed lines in surviving files
        # and deleted files are always present in the measured review payload alongside
        # targeted TreeDB symbol/blast-radius/caller context.
        pr_diff_text = run_git(repo_dir, "-c", "core.quotepath=false", "diff", f"{base_sha}..{head_sha}")
        total_bytes += len(pr_diff_text.encode("utf-8"))
        changed_files, hunks = extract_diff_changed_files_and_hunks(repo_dir, base_sha, head_sha)
        deleted_files = extract_diff_deleted_files(repo_dir, base_sha, head_sha)
        deleted_set = set(deleted_files)
        live_changed_files = [p for p in changed_files if p not in deleted_set]
        changed_set = set(changed_files)
        changed_code_spans: list[dict[str, Any]] = []
        covered_by_body: dict[str, list[tuple[int, int]]] = {}
        if live_changed_files:
            for idx in range(0, len(live_changed_files), 8):
                batch_paths = live_changed_files[idx : idx + 8]
                outlines, nbytes = client.call_tool(
                    "find_symbol",
                    {
                        "paths": batch_paths,
                        "defs_only": True,
                        "include_body": True,
                        "limit": 500,
                        "ref": head_sha,
                    },
                )
                total_bytes += nbytes
                ok, err = verify_snapshot_no_drift(outlines, head_sha)
                if not ok:
                    drift_failures += 1
                    drift_errors.append(f"find_symbol: {err}")
                for hit in outlines.get("hits") or outlines.get("symbols") or []:
                    kind = str(hit.get("kind") or "").lower()
                    name = str(hit.get("name") or "")
                    path = str(hit.get("path") or "")
                    sline = int(hit.get("start_line") or hit.get("line") or 0)
                    eline = int(hit.get("end_line") or sline)
                    body = str(hit.get("body") or "")
                    if body and path and sline > 0:
                        body_end = sline + max(1, len(body.splitlines())) - 1
                        covered_by_body.setdefault(path, []).append((sline, body_end))
                    if not name or (kind and kind not in {"function", "method", "func"}):
                        continue
                    ranges = hunks.get(path) or []
                    if not ranges or any(not (eline < rs or sline > re_) for rs, re_ in ranges):
                        if name not in symbols_used:
                            symbols_used.append(name)

            # Fetch tight hunk windows (split into <=100-line chunks so get_file_context's
            # 120-line clamp never truncates long hunks) for every changed hunk not covered
            # by a returned symbol body.
            for path in live_changed_files:
                cov = covered_by_body.get(path) or []
                for rs, re_ in hunks.get(path) or []:
                    if any(cs <= rs and ce >= re_ for cs, ce in cov):
                        continue
                    win_start = max(1, rs - 5)
                    win_end = re_ + 5
                    cur = win_start
                    while cur <= win_end:
                        chunk_end = min(win_end, cur + 99)
                        changed_code_spans.append(
                            {
                                "path": path,
                                "start_line": cur,
                                "end_line": chunk_end,
                            }
                        )
                        cur = chunk_end + 1

        caller_spans = []
        seen_caller_files = set()
        for sym in symbols_used[:3]:
            blast, b_bytes = client.call_tool(
                "code_graph",
                {
                    "symbol": sym,
                    "mode": "blast_radius",
                    "depth": 2,
                    "include_tests": False,
                    "ref": head_sha,
                },
            )
            total_bytes += b_bytes
            ok, err = verify_snapshot_no_drift(blast, head_sha)
            if not ok:
                drift_failures += 1
                drift_errors.append(f"code_graph({sym}): {err}")
            for edge in blast.get("blast_radius") or blast.get("callers") or []:
                p = str(edge.get("path") or "")
                ln = int(edge.get("line") or 1)
                if p and p not in changed_set and p not in seen_caller_files:
                    seen_caller_files.add(p)
                    untouched_callers.append(p)
                    if len(caller_spans) < 6:
                        caller_spans.append(
                            {"path": p, "start_line": max(1, ln - 10), "end_line": ln + 15}
                        )

        pack, p_bytes = client.call_tool(
            "memory_pack",
            {
                "query": " ".join(changed_files[:6]) or "review",
                "ref": head_sha,
                "max_tokens": 1200,
            },
        )
        total_bytes += p_bytes
        # memory_pack may not emit a commit snapshot on pre-Wave-3 servers; only record
        # snapshot drift errors when the server returns a snapshot block, and track whether
        # memory_pack itself was snapshot-verified.
        memory_pack_verified = False
        if isinstance(pack.get("snapshot"), dict):
            ok, err = verify_snapshot_no_drift(pack, head_sha)
            if ok:
                memory_pack_verified = True
            else:
                drift_failures += 1
                drift_errors.append(f"memory_pack: {err}")

        seen_fallbacks: set[tuple[str, str]] = set()
        fetch_spans = changed_code_spans + caller_spans
        for idx in range(0, len(fetch_spans), 8):
            ctx_resp, ctx_bytes = client.call_tool(
                "get_file_context", {"paths": fetch_spans[idx : idx + 8], "ref": head_sha}
            )
            total_bytes += ctx_bytes + _git_fallback_bytes_for_context_errors(
                repo_dir, head_sha, ctx_resp, seen_fallbacks
            )
            ok, err = verify_snapshot_no_drift(ctx_resp, head_sha)
            if not ok:
                drift_failures += 1
                drift_errors.append(f"get_file_context: {err}")

        # Include deleted-file content at base_sha so legacy review context covers deletions.
        for idx in range(0, len(deleted_files), 8):
            del_batch = [{"path": p, "full": True} for p in deleted_files[idx : idx + 8]]
            del_resp, del_bytes = client.call_tool(
                "get_file_context", {"paths": del_batch, "ref": base_sha}
            )
            total_bytes += del_bytes + _git_fallback_bytes_for_context_errors(
                repo_dir, base_sha, del_resp, seen_fallbacks
            )
            ok, err = verify_snapshot_no_drift(del_resp, base_sha)
            if not ok:
                drift_failures += 1
                drift_errors.append(f"get_file_context(deleted@base): {err}")

    elapsed_ms = (time.perf_counter() - t0) * 1000.0
    return {
        "elapsed_ms": round(elapsed_ms, 3),
        "payload_bytes": total_bytes,
        "est_tokens": est_tokens(total_bytes),
        "drift_failures": drift_failures,
        "drift_errors": drift_errors,
        "symbols_used": symbols_used,
        "untouched_callers": sorted(untouched_callers),
        "memory_pack_verified": memory_pack_verified,
        "mode": "review_context" if use_review_context else "legacy_multi_call",
    }


def create_synthetic_test_repo(root: Path) -> dict[str, Any]:
    """Create a deterministic multi-commit Go repo with 3 PR branches for --self-test."""
    repo = root / "synthetic-pr-repo"
    repo.mkdir(parents=True, exist_ok=True)
    run_git(repo, "init", "-b", "main")
    run_git(repo, "config", "user.email", "bench@treedb.dev")
    run_git(repo, "config", "user.name", "TreeDB Bench")
    run_git(repo, "config", "commit.gpgsign", "false")

    (repo / "go.mod").write_text("module example.com/billing\n\ngo 1.24\n", encoding="utf-8")
    (repo / "pricing").mkdir()
    (repo / "checkout").mkdir()
    (repo / "invoice").mkdir()
    (repo / "api").mkdir()

    (repo / "pricing" / "pricing.go").write_text(
        "package pricing\n\n"
        "// CalculatePrice computes total cents for seats and unit price.\n"
        "func CalculatePrice(seats int, unitCents int) int {\n"
        "\tif seats <= 0 {\n"
        "\t\treturn 0\n"
        "\t}\n"
        "\treturn seats * unitCents\n"
        "}\n",
        encoding="utf-8",
    )
    (repo / "checkout" / "checkout.go").write_text(
        'package checkout\n\nimport "example.com/billing/pricing"\n\n'
        "func QuoteOrder(seats int, unit int) int {\n"
        "\treturn pricing.CalculatePrice(seats, unit)\n"
        "}\n",
        encoding="utf-8",
    )
    (repo / "invoice" / "invoice.go").write_text(
        'package invoice\n\nimport "example.com/billing/pricing"\n\n'
        "func MonthlyBill(seats int, unit int) int {\n"
        "\t// Padding lines so full-file reads exceed targeted spans\n"
        + "".join(f"\t// audit_comment_{i:02d}\n" for i in range(45))
        + "\treturn pricing.CalculatePrice(seats, unit)\n"
        "}\n",
        encoding="utf-8",
    )
    (repo / "api" / "handler.go").write_text(
        'package api\n\nimport "example.com/billing/checkout"\n\n'
        "func HandleQuote(seats int) int {\n"
        + "".join(f"\t// handler_doc_{i:02d}\n" for i in range(45))
        + "\treturn checkout.QuoteOrder(seats, 1000)\n"
        "}\n",
        encoding="utf-8",
    )
    run_git(repo, "add", ".")
    run_git(repo, "commit", "-m", "base: initial billing repo")
    base_sha = run_git(repo, "rev-parse", "HEAD").strip()

    head_shas: list[str] = []
    for idx in range(1, 4):
        branch = f"pr-{idx}"
        run_git(repo, "checkout", "-b", branch, base_sha)
        (repo / "pricing" / "pricing.go").write_text(
            "package pricing\n\n"
            f"// CalculatePrice PR {idx} applies floor-division tier discount.\n"
            "func CalculatePrice(seats int, unitCents int) int {\n"
            "\tif seats <= 0 {\n"
            "\t\treturn 0\n"
            "\t}\n"
            f"\tdiscount := {idx * 5}\n"
            "\treturn (seats * unitCents * (100 - discount)) / 100\n"
            "}\n",
            encoding="utf-8",
        )
        run_git(repo, "add", "pricing/pricing.go")
        run_git(repo, "commit", "-m", f"pr-{idx}: adjust discount to {idx*5}%")
        head_shas.append(run_git(repo, "rev-parse", "HEAD").strip())

    run_git(repo, "checkout", "main")
    return {"repo_dir": repo, "base_sha": base_sha, "head_shas": head_shas}


def benchmark_repo(
    treedb_bin: str,
    repo_dir: Path,
    base_sha: str,
    head_shas: list[str],
    iters: int = 5,
    concurrent_prs: int = 10,
    force_review_context: str = "auto",
) -> dict[str, Any]:
    if not head_shas:
        raise ValueError("at least one head_sha is required")
    if iters <= 0:
        raise ValueError("--iters must be >= 1")
    if concurrent_prs <= 0:
        raise ValueError("--concurrent-prs must be >= 1")

    resolved_base = run_git(repo_dir, "rev-parse", f"{base_sha}^{{commit}}").strip()
    resolved_heads = [run_git(repo_dir, "rev-parse", f"{h}^{{commit}}").strip() for h in head_shas]

    with tempfile.TemporaryDirectory(prefix="treedb_review_sysbench_") as td:
        td_path = Path(td)
        data_dir = td_path / "base-db"
        # Always pin the indexed checkout to a clean detached worktree at resolved_base
        # so SyncRepo records WorkingTreeClean=true even if repo_dir has uncommitted edits.
        pinned_wt = td_path / "base-worktree"
        run_git(repo_dir, "worktree", "add", "--detach", str(pinned_wt), resolved_base)
        daemon_repo = pinned_wt

        daemon = TreeDBDaemon(treedb_bin, daemon_repo, data_dir)
        try:
            base_sync_ms = daemon.sync_base()
            daemon.start()
            probe_client = MCPClient(daemon.url)
            probe_client.initialize()
            full_tools, full_schema_bytes = probe_client.list_tools()
            has_review_ctx = "review_context" in full_tools
            if force_review_context == "on":
                use_review_ctx = True
            elif force_review_context == "off":
                use_review_ctx = False
            else:
                use_review_ctx = has_review_ctx

            # Check whether server actually narrows the tool surface for X-TreeDB-Profile: review.
            review_profile_supported = False
            review_schema_bytes = 0
            try:
                rev_client = MCPClient(daemon.url, profile="review")
                rev_client.initialize()
                rev_tools, review_schema_bytes = rev_client.list_tools()
                review_profile_supported = len(rev_tools) > 0 and set(rev_tools) != set(full_tools)
            except Exception:
                review_profile_supported = False

            active_profile = "review" if (use_review_ctx and review_profile_supported) else ""
            client = MCPClient(daemon.url, profile=active_profile)
            client.initialize()

            # 1. Measure sequential overlay latency + token-diet across PR heads.
            treedb_latencies: list[float] = []
            naive_latencies: list[float] = []
            treedb_bytes_total = 0
            naive_bytes_total = 0
            drift_failures = 0
            drift_errors: list[str] = []
            per_pr_results: list[dict[str, Any]] = []

            seq_runs = max(iters, len(resolved_heads))
            for i in range(seq_runs):
                hsha = resolved_heads[i % len(resolved_heads)]
                td_res = run_treedb_review_query(client, daemon_repo, resolved_base, hsha, use_review_ctx)
                treedb_latencies.append(td_res["elapsed_ms"])
                drift_failures += td_res["drift_failures"]
                drift_errors.extend(td_res["drift_errors"])

                naive_res = run_naive_baseline_for_pr(
                    daemon_repo, resolved_base, hsha, td_res["symbols_used"]
                )
                naive_latencies.append(naive_res["elapsed_ms"])

                if i < len(resolved_heads):
                    treedb_bytes_total += td_res["payload_bytes"]
                    naive_bytes_total += naive_res["payload_bytes"]
                    per_pr_results.append(
                        {
                            "head_sha": hsha,
                            "treedb_ms": td_res["elapsed_ms"],
                            "treedb_bytes": td_res["payload_bytes"],
                            "treedb_tokens": td_res["est_tokens"],
                            "naive_ms": naive_res["elapsed_ms"],
                            "naive_bytes": naive_res["payload_bytes"],
                            "naive_tokens": naive_res["est_tokens"],
                            "untouched_callers": td_res["untouched_callers"],
                            "symbols_used": td_res["symbols_used"],
                        }
                    )

            # 2. Measure concurrent multi-PR stress against single persistent daemon.
            conc_latencies: list[float] = []
            conc_errors = 0
            conc_drift_failures = 0
            rss_samples: list[dict[str, Any]] = [sample_rss_mib(daemon.pid)]

            def worker(idx: int) -> dict[str, Any]:
                hsha = resolved_heads[idx % len(resolved_heads)]
                c = MCPClient(daemon.url, profile=active_profile)
                return run_treedb_review_query(c, daemon_repo, resolved_base, hsha, use_review_ctx)

            with concurrent.futures.ThreadPoolExecutor(max_workers=concurrent_prs) as ex:
                futs = [ex.submit(worker, idx) for idx in range(concurrent_prs)]
                for fut in concurrent.futures.as_completed(futs):
                    rss_samples.append(sample_rss_mib(daemon.pid))
                    try:
                        res = fut.result()
                        conc_latencies.append(res["elapsed_ms"])
                        conc_drift_failures += res["drift_failures"]
                        drift_errors.extend(res["drift_errors"])
                    except Exception as exc:
                        conc_errors += 1
                        drift_errors.append(f"concurrent error: {exc}")

            rss_samples.append(sample_rss_mib(daemon.pid))
            steady_rss = rss_samples[-1]["rss_mib"]
            peak_rss = max(s["peak_rss_mib"] for s in rss_samples)
            rss_peak_is_hwm = any(bool(s.get("peak_is_hwm")) for s in rss_samples)
        finally:
            daemon.stop()
            if pinned_wt is not None:
                subprocess.run(
                    ["git", "-C", str(repo_dir), "worktree", "remove", "--force", str(pinned_wt)],
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    check=False,
                )

    treedb_tok = est_tokens(treedb_bytes_total)
    naive_tok = est_tokens(naive_bytes_total)
    reduction_x = round(naive_bytes_total / treedb_bytes_total, 2) if treedb_bytes_total > 0 else 0.0
    reduction_pct = (
        round((1.0 - (treedb_bytes_total / naive_bytes_total)) * 100.0, 1)
        if naive_bytes_total > 0
        else 0.0
    )

    return {
        "repo_dir": str(repo_dir),
        "base_sha": resolved_base,
        "head_shas_count": len(resolved_heads),
        "iters": iters,
        "concurrent_prs": concurrent_prs,
        "mode": "review_context" if use_review_ctx else "legacy_multi_call",
        "server_capabilities": {
            "has_review_context": has_review_ctx,
            "review_profile_supported": review_profile_supported,
            "full_tools_list_bytes": full_schema_bytes,
            "review_tools_list_bytes": review_schema_bytes,
        },
        "base_cold_sync_ms": round(base_sync_ms, 2),
        "overlay_latency_ms": {
            "p50": percentile(treedb_latencies, 50),
            "p95": percentile(treedb_latencies, 95),
            "naive_grep_read_p50": percentile(naive_latencies, 50),
            "naive_grep_read_p95": percentile(naive_latencies, 95),
        },
        "token_diet": {
            "treedb_bytes": treedb_bytes_total,
            "treedb_est_tokens": treedb_tok,
            "naive_bytes": naive_bytes_total,
            "naive_est_tokens": naive_tok,
            "reduction_x": reduction_x,
            "reduction_pct": reduction_pct,
        },
        "concurrent_stress": {
            "requests": max(1, concurrent_prs),
            "errors": conc_errors,
            "drift_failures": conc_drift_failures,
            "p50_ms": percentile(conc_latencies, 50),
            "p95_ms": percentile(conc_latencies, 95),
            "steady_rss_mib": steady_rss,
            "peak_rss_mib": peak_rss,
            "rss_peak_is_hwm": rss_peak_is_hwm,
        },
        "total_drift_failures": drift_failures + conc_drift_failures,
        "drift_errors": drift_errors,
        "per_pr": per_pr_results,
    }


def render_markdown(report: dict[str, Any]) -> str:
    ov = report["overlay_latency_ms"]
    td = report["token_diet"]
    cs = report["concurrent_stress"]
    caps = report["server_capabilities"]
    delta_str = f"-{td['reduction_pct']}%" if td["reduction_pct"] >= 0 else f"+{abs(td['reduction_pct'])}%"
    rss_label = "Peak (VmHWM)" if cs.get("rss_peak_is_hwm") else "Max Sampled"
    lines = [
        "# Deterministic PR-Review Systems Benchmark",
        "",
        f"- **Mode:** `{report['mode']}` (has `review_context`: `{caps['has_review_context']}`, `X-TreeDB-Profile: review`: `{caps['review_profile_supported']}`)",
        f"- **Base SHA:** `{report['base_sha'][:12]}` · **PR Heads:** `{report['head_shas_count']}` · **Iterations:** `{report['iters']}` · **Concurrent PRs:** `{report['concurrent_prs']}`",
        f"- **Total Drift Failures:** `{report['total_drift_failures']}` (must be `0`)",
        "",
        "| Metric | TreeDB (`ref=<head_sha>`) | Baseline (`git diff/grep` + Full Reads) | Notes |",
        "| --- | ---: | ---: | --- |",
        f"| **Cold Base Sync (1-time)** | `{report['base_cold_sync_ms']} ms` | — | Paid once per repo, not per PR push |",
        f"| **PR Overlay Assembly p50 / p95** | `{ov['p50']} / {ov['p95']} ms` | `{ov['naive_grep_read_p50']} / {ov['naive_grep_read_p95']} ms` | Zero re-indexing per PR commit |",
        f"| **Review Context Payload (bytes / est. tokens)** | `{td['treedb_bytes']} B` (`{td['treedb_est_tokens']}` tok) | `{td['naive_bytes']} B` (`{td['naive_est_tokens']}` tok) | **`{td['reduction_x']}x` (`{delta_str}`)** |",
        f"| **Concurrent {cs['requests']}-PR Stress p50 / p95** | `{cs['p50_ms']} / {cs['p95_ms']} ms` | — | `errors={cs['errors']}`, `drift_failures={cs['drift_failures']}` |",
        f"| **Daemon Steady / {rss_label} RSS** | `{cs['steady_rss_mib']} / {cs['peak_rss_mib']} MiB` | — | Single persistent daemon |",
    ]
    return "\n".join(lines) + "\n"


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Deterministic PR-review systems benchmark for treedb-repo-mcp.")
    p.add_argument("--treedb-bin", default=shutil.which("treedb-repo-mcp") or "treedb-repo-mcp")
    p.add_argument("--repo-dir", default="")
    p.add_argument("--base-sha", default="")
    p.add_argument("--head-shas", default="", help="Comma-separated PR head SHAs")
    p.add_argument("--manifest", default="", help="Optional manifest JSON containing base_sha/head_sha tasks")
    p.add_argument("--iters", type=int, default=5)
    p.add_argument("--concurrent-prs", type=int, default=10)
    p.add_argument("--use-review-context", choices=["auto", "on", "off"], default="auto")
    p.add_argument("--out-json", default="")
    p.add_argument("--out-md", default="")
    p.add_argument("--self-test", action="store_true", help="Run against a generated synthetic Go git repo")
    return p.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    if args.iters <= 0:
        raise SystemExit("ERROR: --iters must be >= 1")
    if args.concurrent_prs <= 0:
        raise SystemExit("ERROR: --concurrent-prs must be >= 1")
    if args.self_test:
        with tempfile.TemporaryDirectory(prefix="treedb_review_selftest_") as td:
            info = create_synthetic_test_repo(Path(td))
            report = benchmark_repo(
                treedb_bin=args.treedb_bin,
                repo_dir=info["repo_dir"],
                base_sha=info["base_sha"],
                head_shas=info["head_shas"],
                iters=args.iters,
                concurrent_prs=args.concurrent_prs,
                force_review_context=args.use_review_context,
            )
    else:
        if not args.repo_dir:
            raise SystemExit("ERROR: --repo-dir is required unless --self-test is set")
        repo_dir = Path(args.repo_dir)
        base_sha = args.base_sha.strip()
        head_shas = [s.strip() for s in args.head_shas.split(",") if s.strip()]
        if args.manifest:
            manifest = json.loads(Path(args.manifest).read_text(encoding="utf-8"))
            tasks = manifest.get("tasks") or manifest.get("prs") or []
            manifest_bases: set[str] = set()
            for t in tasks:
                raw_b = str(t.get("base_sha") or "").strip()
                if not raw_b:
                    continue
                try:
                    resolved_b = run_git(repo_dir, "rev-parse", f"{raw_b}^{{commit}}").strip().lower()
                except Exception:
                    resolved_b = raw_b.lower()
                manifest_bases.add(resolved_b)
            if not base_sha:
                if len(manifest_bases) > 1:
                    raise SystemExit(
                        f"ERROR: manifest specifies {len(manifest_bases)} distinct base commits; "
                        "pass --base-sha explicitly or use a single-base manifest"
                    )
                if len(manifest_bases) == 1:
                    base_sha = next(iter(manifest_bases))
            for t in tasks:
                hs = str(t.get("head_sha") or "").strip()
                if hs and hs not in head_shas:
                    head_shas.append(hs)
        if not base_sha or not head_shas:
            raise SystemExit("ERROR: --base-sha and --head-shas (or --manifest) are required")
        report = benchmark_repo(
            treedb_bin=args.treedb_bin,
            repo_dir=repo_dir,
            base_sha=base_sha,
            head_shas=head_shas,
            iters=args.iters,
            concurrent_prs=args.concurrent_prs,
            force_review_context=args.use_review_context,
        )

    md = render_markdown(report)
    if args.out_json:
        Path(args.out_json).parent.mkdir(parents=True, exist_ok=True)
        Path(args.out_json).write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    if args.out_md:
        Path(args.out_md).parent.mkdir(parents=True, exist_ok=True)
        Path(args.out_md).write_text(md, encoding="utf-8")
    print(md)
    if report["total_drift_failures"] > 0 or report["concurrent_stress"]["errors"] > 0:
        print(f"FAIL: drift_failures={report['total_drift_failures']} errors={report['concurrent_stress']['errors']}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
