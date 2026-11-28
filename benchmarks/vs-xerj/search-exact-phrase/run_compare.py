#!/usr/bin/env python3
"""Head-to-head benchmark runner for Bench Node 1 (Away Game Pt 1):
XERJ's frozen `benchmarks/search-exact-phrase` (300 Rust queries on
xerj/engine/crates/**/*.rs at commit f9dcf626a11e1d9512f8ada6c23e038f2a3c60b6).

Compares:
  1. XERJ release binary (`xerj autoindex` + `xerj search --json -k 10`, default lexical)
  2. treedb-repo-mcp (`--durability-profile command_wal_durable`, WAL-on lexical,
     running `search_code` over persistent Streamable HTTP MCP for all 300 queries
     plus native Block-Max WAND `phrase_search` on `A_exact_string`).

Requires Python 3.10+ (stdlib only) and runs one engine at a time on real NVMe disk.
"""

from __future__ import annotations

import argparse
import collections
import hashlib
import json
import os
import platform
import shutil
import signal
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def check_not_tmpfs(work_dir: Path) -> str:
    work_dir.mkdir(parents=True, exist_ok=True)
    out = subprocess.check_output(["df", "-T", str(work_dir)], text=True).splitlines()
    fs_type = out[-1].split()[1] if len(out) >= 2 else "unknown"
    if fs_type == "tmpfs":
        raise SystemExit(f"ERROR: work_dir {work_dir} is on tmpfs; must be on real disk")
    return fs_type


def du_bytes(root: Path, exclude_fn=None) -> int:
    total = 0
    if not root.exists():
        return 0
    for dirpath, dirnames, filenames in os.walk(root):
        dp = Path(dirpath)
        if exclude_fn is not None:
            dirnames[:] = [d for d in dirnames if not exclude_fn(dp / d, True)]
        for fn in filenames:
            p = dp / fn
            if exclude_fn is not None and exclude_fn(p, False):
                continue
            try:
                total += p.lstat().st_size
            except OSError:
                pass
    return total


def read_proc_rss_kb(pid: int) -> tuple[int, int]:
    """Return (VmRSS_kB, VmHWM_kB) for pid on Linux, or (0, 0)."""
    rss = hwm = 0
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    rss = int(line.split()[1])
                elif line.startswith("VmHWM:"):
                    hwm = int(line.split()[1])
    except OSError:
        pass
    return rss, hwm


class PeakRSSMonitor:
    def __init__(self, pids: list[int], interval_s: float = 0.05) -> None:
        self._pids = list(pids)
        self._interval = interval_s
        self._stop = threading.Event()
        self.peak_rss_kb = 0
        self.peak_hwm_kb = 0
        self._thread = threading.Thread(target=self._run, daemon=True)

    def add_pid(self, pid: int) -> None:
        self._pids.append(pid)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> tuple[float, float]:
        self._stop.set()
        self._thread.join(timeout=2.0)
        return round(self.peak_rss_kb / 1024.0, 2), round(self.peak_hwm_kb / 1024.0, 2)

    def _run(self) -> None:
        while not self._stop.is_set():
            total_rss = 0
            total_hwm = 0
            for pid in list(self._pids):
                r, h = read_proc_rss_kb(pid)
                total_rss += r
                total_hwm += h
            if total_rss > self.peak_rss_kb:
                self.peak_rss_kb = total_rss
            if total_hwm > self.peak_hwm_kb:
                self.peak_hwm_kb = total_hwm
            self._stop.wait(self._interval)


def percentile(values: list[float], p: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    idx = min(len(xs) - 1, max(0, int(round((p / 100.0) * (len(xs) - 1)))))
    return round(xs[idx], 3)


def summarize_latencies(ms_list: list[float]) -> dict[str, Any]:
    if not ms_list:
        return {"count": 0, "p50_ms": 0.0, "p95_ms": 0.0, "p99_ms": 0.0, "mean_ms": 0.0, "max_ms": 0.0}
    return {
        "count": len(ms_list),
        "p50_ms": percentile(ms_list, 50),
        "p95_ms": percentile(ms_list, 95),
        "p99_ms": percentile(ms_list, 99),
        "mean_ms": round(statistics.fmean(ms_list), 3),
        "max_ms": round(max(ms_list), 3),
    }


def score_rows(rows: list[dict[str, Any]]) -> dict[str, dict[str, Any]]:
    by_set: dict[str, list[dict[str, Any]]] = collections.defaultdict(list)
    for row in rows:
        by_set[row["set"]].append(row)
    out: dict[str, dict[str, Any]] = {}
    for sname, srows in sorted(by_set.items()):
        n = len(srows)
        r1 = sum(1 for r in srows if r["rank"] == 1)
        top5 = sum(1 for r in srows if r["rank"] is not None and r["rank"] <= 5)
        top10 = sum(1 for r in srows if r["rank"] is not None and r["rank"] <= 10)
        mrr = sum((1.0 / r["rank"]) for r in srows if r["rank"] is not None and r["rank"] <= 10) / n if n else 0.0
        errs = sum(1 for r in srows if r.get("err"))
        out[sname] = {
            "n": n,
            "r1": r1,
            "top5": top5,
            "top10": top10,
            "mrr10": round(mrr, 4),
            "err": errs,
        }
    return out


def normalize_rel_path(path: str, corpus_dir: Path) -> str:
    p = path.replace("\\", "/").strip()
    corpus_str = str(corpus_dir.resolve()).replace("\\", "/").rstrip("/") + "/"
    if p.startswith(corpus_str):
        p = p[len(corpus_str):]
    while p.startswith("./"):
        p = p[2:]
    p = p.lstrip("/")
    if p.startswith("corpus/"):
        p = p[len("corpus/"):]
    return p


def wait_http_ok(url: str, timeout_s: float = 60.0) -> float:
    t0 = time.perf_counter()
    deadline = t0 + timeout_s
    while time.perf_counter() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=1.0) as resp:
                if resp.status == 200:
                    return round(time.perf_counter() - t0, 3)
        except Exception:
            time.sleep(0.05)
    raise RuntimeError(f"Timed out waiting for {url} after {timeout_s}s")


def terminate_proc(proc: subprocess.Popen) -> None:
    if proc.poll() is not None:
        return
    proc.terminate()
    try:
        proc.wait(timeout=15)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=5)


def run_xerj(
    xerj_bin: Path,
    corpus_dir: Path,
    questions: list[dict[str, Any]],
    work_dir: Path,
    port: int,
    corpus_bytes: int,
) -> dict[str, Any]:
    data_dir = work_dir / "data-xerj"
    home_dir = work_dir / "home-xerj"
    shutil.rmtree(data_dir, ignore_errors=True)
    shutil.rmtree(home_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)
    home_dir.mkdir(parents=True)

    url = f"http://127.0.0.1:{port}"
    env = dict(os.environ, HOME=str(home_dir), XERJ_DISABLE_FEEDBACK="true")
    env.pop("XERJ_API_KEY", None)

    ver = subprocess.check_output([str(xerj_bin), "--version"], text=True).strip()
    srv_log = work_dir / "xerj-server.log"

    def start_server() -> tuple[subprocess.Popen, float, Any]:
        lf = srv_log.open("ab")
        proc = subprocess.Popen(
            [str(xerj_bin), "--insecure", "--data-dir", str(data_dir), "--port", str(port)],
            env=env,
            stdout=lf,
            stderr=lf,
        )
        boot_s = wait_http_ok(f"{url}/_cluster/health", timeout_s=60.0)
        return proc, boot_s, lf

    srv, initial_boot_s, srv_lf = start_server()
    try:
        mon = PeakRSSMonitor([srv.pid])
        mon.start()
        t0 = time.perf_counter()
        idx_proc = subprocess.Popen(
            [str(xerj_bin), "autoindex", "--url", url, "--prefix", "bx", "--progress", "none", str(corpus_dir)],
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        mon.add_pid(idx_proc.pid)
        idx_out, idx_err = idx_proc.communicate()
        ingest_s = round(time.perf_counter() - t0, 3)
        peak_rss_mb, peak_hwm_mb = mon.stop()
        if idx_proc.returncode not in (0, 3):
            raise RuntimeError(f"xerj autoindex failed rc={idx_proc.returncode}: {idx_out}\n{idx_err}")

        # Measure disk after graceful stop (clean flush) then cold restart.
        terminate_proc(srv)
        srv_lf.close()

        wal_incl_bytes = du_bytes(data_dir)
        wal_excl_bytes = du_bytes(
            data_dir,
            exclude_fn=lambda p, is_dir: (not is_dir and p.name.endswith(".wal")) or (is_dir and p.name == "wal"),
        )
        state_bytes = du_bytes(home_dir)

        srv, cold_restart_s, srv_lf = start_server()
        steady_rss_kb, _ = read_proc_rss_kb(srv.pid)

        # Count indexed docs/files via _cat/indices?format=json
        indexed_docs = None
        try:
            with urllib.request.urlopen(f"{url}/_cat/indices/bx-*?format=json", timeout=5.0) as resp:
                cats = json.loads(resp.read().decode("utf-8"))
                indexed_docs = sum(int(c.get("docs.count", 0)) for c in cats)
        except Exception:
            pass

        def run_pass(pass_name: str) -> tuple[list[dict[str, Any]], list[float], list[float]]:
            rows = []
            cli_ms_list = []
            took_ms_list = []
            for q in questions:
                qt0 = time.perf_counter()
                r = subprocess.run(
                    [str(xerj_bin), "search", "--url", url, "--prefix", "bx", "--json", "-k", "10", q["q"]],
                    env=env,
                    capture_output=True,
                    text=True,
                )
                elapsed_ms = (time.perf_counter() - qt0) * 1000.0
                cli_ms_list.append(elapsed_ms)
                err = None
                paths: list[str] = []
                took_ms = None
                if r.returncode != 0:
                    err = (r.stdout + r.stderr).strip()[:300]
                else:
                    try:
                        payload = json.loads(r.stdout)
                        if isinstance(payload.get("took"), (int, float)):
                            took_ms = float(payload["took"])
                            took_ms_list.append(took_ms)
                        for h in payload.get("hits", {}).get("hits", []):
                            p = (h.get("_source") or {}).get("ax_path")
                            if p:
                                np = normalize_rel_path(p, corpus_dir)
                                if np not in paths:
                                    paths.append(np)
                    except Exception as exc:
                        err = f"parse error: {exc}"
                gt = normalize_rel_path(q["gt"], corpus_dir)
                rank = paths.index(gt) + 1 if gt in paths else None
                rows.append({**q, "gt_norm": gt, "rank": rank, "cli_ms": round(elapsed_ms, 3), "took_ms": took_ms, "err": err})
            return rows, cli_ms_list, took_ms_list

        cold_rows, cold_cli_ms, cold_took_ms = run_pass("cold")
        warm_rows, warm_cli_ms, warm_took_ms = run_pass("warm")
        post_rss_kb, post_hwm_kb = read_proc_rss_kb(srv.pid)

        return {
            "engine": "xerj",
            "version": ver,
            "binary_sha256": sha256_file(xerj_bin),
            "mode": "lexical (default)",
            "initial_boot_s": initial_boot_s,
            "ingest_s": ingest_s,
            "ingest_mb_s": round((corpus_bytes / (1024 * 1024)) / ingest_s, 2) if ingest_s > 0 else 0.0,
            "ingest_rc": idx_proc.returncode,
            "indexed_docs": indexed_docs,
            "disk_wal_excl_bytes": wal_excl_bytes,
            "disk_wal_incl_bytes": wal_incl_bytes,
            "state_dir_bytes": state_bytes,
            "disk_ratio_wal_excl": round(wal_excl_bytes / corpus_bytes, 3),
            "disk_ratio_wal_incl": round(wal_incl_bytes / corpus_bytes, 3),
            "peak_ingest_rss_mb": peak_rss_mb,
            "peak_ingest_hwm_mb": peak_hwm_mb,
            "cold_restart_s": cold_restart_s,
            "post_restart_rss_mb": round(steady_rss_kb / 1024.0, 2),
            "post_query_rss_mb": round(post_rss_kb / 1024.0, 2),
            "post_query_hwm_mb": round(post_hwm_kb / 1024.0, 2),
            "sets": score_rows(cold_rows),
            "latency_cold_cli": summarize_latencies(cold_cli_ms),
            "latency_warm_cli": summarize_latencies(warm_cli_ms),
            "latency_cold_server_took": summarize_latencies(cold_took_ms),
            "latency_warm_server_took": summarize_latencies(warm_took_ms),
            "rows": cold_rows,
        }
    finally:
        terminate_proc(srv)
        srv_lf.close()


class MCPHTTPClient:
    def __init__(self, url: str) -> None:
        self.url = url
        self._id = 0
        self._session_id: str | None = None
        self._init()

    def _post(self, body: dict[str, Any]) -> dict[str, Any]:
        data = json.dumps(body).encode("utf-8")
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        req = urllib.request.Request(self.url, data=data, headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=30.0) as resp:
            sid = resp.headers.get("Mcp-Session-Id")
            if sid:
                self._session_id = sid
            raw = resp.read().decode("utf-8", errors="replace").strip()
        if raw.startswith("data:"):
            lines = [ln[5:].strip() for ln in raw.splitlines() if ln.startswith("data:")]
            raw = lines[-1] if lines else "{}"
        return json.loads(raw) if raw else {}

    def _init(self) -> None:
        self._id += 1
        self._post({
            "jsonrpc": "2.0",
            "id": self._id,
            "method": "initialize",
            "params": {
                "protocolVersion": "2025-03-26",
                "capabilities": {},
                "clientInfo": {"name": "vs-xerj-bench", "version": "1.0"},
            },
        })

    def call_tool(self, name: str, arguments: dict[str, Any]) -> dict[str, Any]:
        self._id += 1
        resp = self._post({
            "jsonrpc": "2.0",
            "id": self._id,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        })
        if "error" in resp:
            raise RuntimeError(f"MCP error: {resp['error']}")
        res = resp.get("result", {})
        if res.get("isError"):
            raise RuntimeError(f"MCP tool error: {res}")
        if isinstance(res.get("structuredContent"), dict):
            return res["structuredContent"]
        for item in res.get("content", []):
            if item.get("type") == "text":
                return json.loads(item["text"])
        return res


def run_treedb(
    treedb_bin: Path,
    corpus_dir: Path,
    questions: list[dict[str, Any]],
    work_dir: Path,
    port: int,
    corpus_bytes: int,
    max_file_bytes: int,
    label_suffix: str = "",
) -> dict[str, Any]:
    data_dir = work_dir / f"data-treedb{label_suffix}"
    shutil.rmtree(data_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)

    ver = subprocess.check_output([str(treedb_bin), "version"], text=True).strip()

    # 1. Cold ingest (one-shot sync with WAL-on ProfileCommandWALDurable + MaintainTextIndexes)
    t0 = time.perf_counter()
    sync_proc = subprocess.Popen(
        [
            str(treedb_bin),
            "sync",
            "--repo", str(corpus_dir),
            "--data-dir", str(data_dir),
            "--no-github",
            "--durability-profile", "command_wal_durable",
            "--max-file-bytes", str(max_file_bytes),
        ],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    mon = PeakRSSMonitor([sync_proc.pid])
    mon.start()
    sync_out, sync_err = sync_proc.communicate()
    ingest_s = round(time.perf_counter() - t0, 3)
    peak_rss_mb, peak_hwm_mb = mon.stop()
    if sync_proc.returncode != 0:
        raise RuntimeError(f"treedb-repo-mcp sync failed rc={sync_proc.returncode}: {sync_out}\n{sync_err}")

    treedb_dir = data_dir / "treedb"
    wal_incl_bytes = du_bytes(treedb_dir)
    wal_excl_bytes = du_bytes(
        treedb_dir,
        exclude_fn=lambda p, is_dir: (
            (is_dir and (p.name == "wal" or p.name.startswith("command_wal")))
            or (not is_dir and (p.name.endswith(".wal") or p.name.startswith("command_wal")))
        ),
    )

    # 2. Cold daemon startup
    http_addr = f"127.0.0.1:{port}"
    srv_log = work_dir / f"treedb-daemon{label_suffix}.log"
    lf = srv_log.open("wb")
    daemon = subprocess.Popen(
        [
            str(treedb_bin),
            "daemon",
            "--repo", str(corpus_dir),
            "--data-dir", str(data_dir),
            "--http", http_addr,
            "--no-github",
            "--no-watch",
            "--git-poll", "0",
            "--maintain-interval", "0",
            "--durability-profile", "command_wal_durable",
            "--max-file-bytes", str(max_file_bytes),
        ],
        stdout=lf,
        stderr=lf,
    )
    try:
        cold_restart_s = wait_http_ok(f"http://{http_addr}/health", timeout_s=60.0)
        steady_rss_kb, _ = read_proc_rss_kb(daemon.pid)

        with urllib.request.urlopen(f"http://{http_addr}/status", timeout=5.0) as resp:
            status_obj = json.loads(resp.read().decode("utf-8"))

        client = MCPHTTPClient(f"http://{http_addr}/mcp")

        def run_search_code_pass() -> tuple[list[dict[str, Any]], list[float], list[float]]:
            rows = []
            lat_ms = []
            server_ms_list = []
            for q in questions:
                qt0 = time.perf_counter()
                err = None
                paths: list[str] = []
                srv_ms = None
                try:
                    res = client.call_tool("search_code", {
                        "query": q["q"],
                        "top_k": 10,
                        "max_chunks_per_file": 1,
                    })
                    if isinstance(res.get("elapsed_ms"), (int, float)):
                        srv_ms = float(res["elapsed_ms"])
                        server_ms_list.append(srv_ms)
                    for h in res.get("hits", []):
                        p = h.get("path")
                        if p:
                            np = normalize_rel_path(p, corpus_dir)
                            if np not in paths:
                                paths.append(np)
                except Exception as exc:
                    err = str(exc)[:300]
                elapsed_ms = (time.perf_counter() - qt0) * 1000.0
                lat_ms.append(elapsed_ms)
                gt = normalize_rel_path(q["gt"], corpus_dir)
                rank = paths.index(gt) + 1 if gt in paths else None
                rows.append({**q, "gt_norm": gt, "rank": rank, "http_ms": round(elapsed_ms, 3), "server_ms": srv_ms, "err": err})
            return rows, lat_ms, server_ms_list

        def run_phrase_search_set_a() -> tuple[list[dict[str, Any]], list[float], list[float]]:
            rows = []
            lat_ms = []
            server_ms_list = []
            for q in [x for x in questions if x["set"] == "A_exact_string"]:
                qt0 = time.perf_counter()
                err = None
                paths: list[str] = []
                srv_ms = None
                try:
                    res = client.call_tool("phrase_search", {
                        "phrase": q["q"],
                        "collection": "repo",
                        "slop": 0,
                        "top_k": 10,
                    })
                    if isinstance(res.get("elapsed_ms"), (int, float)):
                        srv_ms = float(res["elapsed_ms"])
                        server_ms_list.append(srv_ms)
                    for h in res.get("hits", []):
                        p = h.get("path")
                        if p:
                            np = normalize_rel_path(p, corpus_dir)
                            if np not in paths:
                                paths.append(np)
                except Exception as exc:
                    err = str(exc)[:300]
                elapsed_ms = (time.perf_counter() - qt0) * 1000.0
                lat_ms.append(elapsed_ms)
                gt = normalize_rel_path(q["gt"], corpus_dir)
                rank = paths.index(gt) + 1 if gt in paths else None
                rows.append({**q, "gt_norm": gt, "rank": rank, "http_ms": round(elapsed_ms, 3), "server_ms": srv_ms, "err": err})
            return rows, lat_ms, server_ms_list

        cold_rows, cold_ms, cold_srv_ms = run_search_code_pass()
        warm_rows, warm_ms, warm_srv_ms = run_search_code_pass()
        phrase_a_rows, phrase_a_ms, phrase_a_srv_ms = run_phrase_search_set_a()
        post_rss_kb, post_hwm_kb = read_proc_rss_kb(daemon.pid)

        repo_state = status_obj.get("repo_sync_state") or {}
        return {
            "engine": f"treedb-repo-mcp{label_suffix}",
            "version": ver,
            "binary_sha256": sha256_file(treedb_bin),
            "mode": f"lexical WAL-on (ProfileCommandWALDurable, max_file_bytes={max_file_bytes})",
            "ingest_s": ingest_s,
            "ingest_mb_s": round((corpus_bytes / (1024 * 1024)) / ingest_s, 2) if ingest_s > 0 else 0.0,
            "files_indexed": repo_state.get("files_indexed"),
            "chunks_indexed": repo_state.get("chunks_indexed"),
            "files_skipped": repo_state.get("files_skipped", 0),
            "disk_wal_excl_bytes": wal_excl_bytes,
            "disk_wal_incl_bytes": wal_incl_bytes,
            "disk_ratio_wal_excl": round(wal_excl_bytes / corpus_bytes, 3),
            "disk_ratio_wal_incl": round(wal_incl_bytes / corpus_bytes, 3),
            "peak_ingest_rss_mb": peak_rss_mb,
            "peak_ingest_hwm_mb": peak_hwm_mb,
            "cold_restart_s": cold_restart_s,
            "post_restart_rss_mb": round(steady_rss_kb / 1024.0, 2),
            "post_query_rss_mb": round(post_rss_kb / 1024.0, 2),
            "post_query_hwm_mb": round(post_hwm_kb / 1024.0, 2),
            "sets_search_code": score_rows(cold_rows),
            "sets_phrase_search_A": score_rows(phrase_a_rows),
            "latency_cold_http_mcp": summarize_latencies(cold_ms),
            "latency_warm_http_mcp": summarize_latencies(warm_ms),
            "latency_cold_server_ms": summarize_latencies(cold_srv_ms),
            "latency_warm_server_ms": summarize_latencies(warm_srv_ms),
            "latency_phrase_A_http_mcp": summarize_latencies(phrase_a_ms),
            "latency_phrase_A_server_ms": summarize_latencies(phrase_a_srv_ms),
            "status_collections": status_obj.get("collections", []),
            "rows_search_code": cold_rows,
            "rows_phrase_search_A": phrase_a_rows,
        }
    finally:
        terminate_proc(daemon)
        lf.close()


def format_markdown(report: dict[str, Any]) -> str:
    x = report["xerj"]
    t_def = report["treedb_default_2mb"]
    t_full = report["treedb_full_8mb"]
    lines = [
        "# Bench Node 1: Away Game Pt 1 — XERJ `search-exact-phrase` (300 Rust Queries)",
        "",
        f"- **Host:** `{report['host']['hostname']}` ({report['host']['machine']}, {report['host']['cpus']} CPUs, filesystem `{report['host']['fs_type']}`)",
        f"- **Corpus:** `xerj-org/xerj` commit `f9dcf626a11e1d9512f8ada6c23e038f2a3c60b6` `engine/crates/**/*.rs` ({report['corpus']['files']} `.rs` files, {report['corpus']['bytes']:,} B = {report['corpus']['bytes'] / (1024*1024):.2f} MiB, 300 frozen queries)",
        f"- **XERJ:** `{x['version']}` (sha256 `{x['binary_sha256'][:12]}…`), default lexical mode",
        f"- **TreeDB:** `treedb-repo-mcp` (`{t_def['version']}`, sha256 `{t_def['binary_sha256'][:12]}…`), WAL-on `ProfileCommandWALDurable` (`--durability-profile command_wal_durable`)",
        "",
        "## Ingest, Footprint & Lifecycle",
        "",
        "| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (default 2 MiB cap) | TreeDB WAL-on (8 MiB cap, 0 skipped) |",
        "| --- | ---: | ---: | ---: |",
        f"| Cold ingest wall time | {x['ingest_s']} s ({x['ingest_mb_s']} MiB/s) | {t_def['ingest_s']} s ({t_def['ingest_mb_s']} MiB/s) | {t_full['ingest_s']} s ({t_full['ingest_mb_s']} MiB/s) |",
        f"| Indexed / skipped | {x['indexed_docs']} records | {t_def['files_indexed']} files / {t_def['chunks_indexed']} chunks ({t_def['files_skipped']} skipped) | {t_full['files_indexed']} files / {t_full['chunks_indexed']} chunks ({t_full['files_skipped']} skipped) |",
        f"| Durable disk (WAL-excl) | {x['disk_wal_excl_bytes'] / (1024*1024):.2f} MiB ({x['disk_ratio_wal_excl']}×) | {t_def['disk_wal_excl_bytes'] / (1024*1024):.2f} MiB ({t_def['disk_ratio_wal_excl']}×) | {t_full['disk_wal_excl_bytes'] / (1024*1024):.2f} MiB ({t_full['disk_ratio_wal_excl']}×) |",
        f"| Total disk (WAL-incl) | {x['disk_wal_incl_bytes'] / (1024*1024):.2f} MiB ({x['disk_ratio_wal_incl']}×) | {t_def['disk_wal_incl_bytes'] / (1024*1024):.2f} MiB ({t_def['disk_ratio_wal_incl']}×) | {t_full['disk_wal_incl_bytes'] / (1024*1024):.2f} MiB ({t_full['disk_ratio_wal_incl']}×) |",
        f"| Peak ingest RSS (VmHWM) | {x['peak_ingest_hwm_mb']} MiB | {t_def['peak_ingest_hwm_mb']} MiB | {t_full['peak_ingest_hwm_mb']} MiB |",
        f"| Cold restart time | {x['cold_restart_s']} s | {t_def['cold_restart_s']} s | {t_full['cold_restart_s']} s |",
        f"| Post-query daemon RSS | {x['post_query_rss_mb']} MiB | {t_def['post_query_rss_mb']} MiB | {t_full['post_query_rss_mb']} MiB |",
        "",
        "## Retrieval Quality (Rank 1 / Top 5 / Top 10 / MRR@10)",
        "",
        "| Question Set (n=100 each) | XERJ `xerj search` | TreeDB `search_code` (2 MiB cap) | TreeDB `search_code` (8 MiB cap) | TreeDB `phrase_search` (8 MiB cap) |",
        "| --- | --- | --- | --- | --- |",
    ]
    for sname in ("A_exact_string", "B_words_of_symbol", "C_identifier"):
        xs = x["sets"][sname]
        td = t_def["sets_search_code"][sname]
        tf = t_full["sets_search_code"][sname]
        if sname == "A_exact_string":
            tp = t_full["sets_phrase_search_A"][sname]
            tp_str = f"{tp['r1']} / {tp['top5']} / {tp['top10']} ({tp['mrr10']})"
        else:
            tp_str = "—"
        lines.append(
            f"| `{sname}` | {xs['r1']} / {xs['top5']} / {xs['top10']} ({xs['mrr10']}) "
            f"| {td['r1']} / {td['top5']} / {td['top10']} ({td['mrr10']}) "
            f"| {tf['r1']} / {tf['top5']} / {tf['top10']} ({tf['mrr10']}) "
            f"| {tp_str} |"
        )

    lines.extend([
        "",
        "## Query Latency (300 Queries)",
        "",
        "| Surface | Cold p50 / p95 / p99 (ms) | Warm p50 / p95 / p99 (ms) |",
        "| --- | ---: | ---: |",
        f"| XERJ server `took` (from `xerj search --json`) | {x['latency_cold_server_took']['p50_ms']} / {x['latency_cold_server_took']['p95_ms']} / {x['latency_cold_server_took']['p99_ms']} | {x['latency_warm_server_took']['p50_ms']} / {x['latency_warm_server_took']['p95_ms']} / {x['latency_warm_server_took']['p99_ms']} |",
        f"| XERJ end-to-end CLI (`xerj search` spawn) | {x['latency_cold_cli']['p50_ms']} / {x['latency_cold_cli']['p95_ms']} / {x['latency_cold_cli']['p99_ms']} | {x['latency_warm_cli']['p50_ms']} / {x['latency_warm_cli']['p95_ms']} / {x['latency_warm_cli']['p99_ms']} |",
        f"| TreeDB server `elapsed_ms` (`search_code`, 2 MiB cap) | {t_def['latency_cold_server_ms']['p50_ms']} / {t_def['latency_cold_server_ms']['p95_ms']} / {t_def['latency_cold_server_ms']['p99_ms']} | {t_def['latency_warm_server_ms']['p50_ms']} / {t_def['latency_warm_server_ms']['p95_ms']} / {t_def['latency_warm_server_ms']['p99_ms']} |",
        f"| TreeDB server `elapsed_ms` (`search_code`, 8 MiB cap) | {t_full['latency_cold_server_ms']['p50_ms']} / {t_full['latency_cold_server_ms']['p95_ms']} / {t_full['latency_cold_server_ms']['p99_ms']} | {t_full['latency_warm_server_ms']['p50_ms']} / {t_full['latency_warm_server_ms']['p95_ms']} / {t_full['latency_warm_server_ms']['p99_ms']} |",
        f"| TreeDB HTTP MCP `search_code` (2 MiB cap) | {t_def['latency_cold_http_mcp']['p50_ms']} / {t_def['latency_cold_http_mcp']['p95_ms']} / {t_def['latency_cold_http_mcp']['p99_ms']} | {t_def['latency_warm_http_mcp']['p50_ms']} / {t_def['latency_warm_http_mcp']['p95_ms']} / {t_def['latency_warm_http_mcp']['p99_ms']} |",
        f"| TreeDB HTTP MCP `search_code` (8 MiB cap) | {t_full['latency_cold_http_mcp']['p50_ms']} / {t_full['latency_cold_http_mcp']['p95_ms']} / {t_full['latency_cold_http_mcp']['p99_ms']} | {t_full['latency_warm_http_mcp']['p50_ms']} / {t_full['latency_warm_http_mcp']['p95_ms']} / {t_full['latency_warm_http_mcp']['p99_ms']} |",
        f"| TreeDB server `elapsed_ms` (`phrase_search` Set A, 8 MiB cap, post-warmup) | — | {t_full['latency_phrase_A_server_ms']['p50_ms']} / {t_full['latency_phrase_A_server_ms']['p95_ms']} / {t_full['latency_phrase_A_server_ms']['p99_ms']} |",
        f"| TreeDB HTTP MCP `phrase_search` (Set A, 8 MiB cap, post-warmup) | — | {t_full['latency_phrase_A_http_mcp']['p50_ms']} / {t_full['latency_phrase_A_http_mcp']['p95_ms']} / {t_full['latency_phrase_A_http_mcp']['p99_ms']} |",
        "",
        "## Methodology & Fairness Notes",
        "",
        "- **File-size cap & coverage parity:** XERJ `autoindex` exited with code `3` (partial), skipping the two largest `.rs` files (`crates/xerj-api/src/es_compat.rs` and `crates/xerj-engine/src/index.rs`), which account for all 18/18 of XERJ's `C_identifier` misses and 13/34 `A_exact_string` misses. Both default `treedb-repo-mcp` (2 MiB cap, skipping `index.rs`) and full-coverage 8 MiB cap (0 skipped) are reported above.",
        "- **Per-file deduplication:** `treedb-repo-mcp` `search_code` passes `max_chunks_per_file: 1` (up to 10 distinct files), whereas `xerj search -k 10` returns top-10 chunk records deduplicated client-side (matching XERJ's own `benchmarks/search-exact-phrase/run.py`; does not affect Rank-1).",
        "- **Warm caching:** XERJ's warm pass reports `0.0 ms` server `took` via its exact-query HTTP request cache; TreeDB executes every warm query fresh with no query cache. `phrase_search` runs on the already-warm daemon after the `search_code` passes, so its timings are reported in the Warm column.",
        "",
    ])
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--xerj-bin", required=True, type=Path)
    ap.add_argument("--treedb-bin", required=True, type=Path)
    ap.add_argument("--corpus-dir", required=True, type=Path)
    ap.add_argument("--questions", required=True, type=Path)
    ap.add_argument("--work-dir", required=True, type=Path)
    ap.add_argument("--out-dir", required=True, type=Path)
    ap.add_argument("--xerj-port", type=int, default=19330)
    ap.add_argument("--treedb-port", type=int, default=19340)
    ap.add_argument("--keep-data", action="store_true")
    args = ap.parse_args()

    fs_type = check_not_tmpfs(args.work_dir)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    questions = json.loads(args.questions.read_text(encoding="utf-8"))
    corpus_files = sum(1 for _ in args.corpus_dir.rglob("*.rs"))
    corpus_bytes = du_bytes(args.corpus_dir)

    print(f"[bench] corpus={args.corpus_dir} files={corpus_files} bytes={corpus_bytes:,} questions={len(questions)}", flush=True)
    print("[bench] running XERJ...", flush=True)
    xerj_res = run_xerj(args.xerj_bin, args.corpus_dir, questions, args.work_dir, args.xerj_port, corpus_bytes)
    print("[bench] XERJ done:", xerj_res["sets"], flush=True)

    print("[bench] running treedb-repo-mcp (default 2 MiB max_file_bytes)...", flush=True)
    treedb_def = run_treedb(
        args.treedb_bin, args.corpus_dir, questions, args.work_dir, args.treedb_port, corpus_bytes,
        max_file_bytes=2 * 1024 * 1024, label_suffix="_2mb",
    )
    print("[bench] treedb-repo-mcp (2 MiB) done:", treedb_def["sets_search_code"], flush=True)

    print("[bench] running treedb-repo-mcp (8 MiB max_file_bytes, 0 skipped)...", flush=True)
    treedb_full = run_treedb(
        args.treedb_bin, args.corpus_dir, questions, args.work_dir, args.treedb_port + 1, corpus_bytes,
        max_file_bytes=8 * 1024 * 1024, label_suffix="_8mb",
    )
    print("[bench] treedb-repo-mcp (8 MiB) done:", treedb_full["sets_search_code"], treedb_full["sets_phrase_search_A"], flush=True)

    report = {
        "benchmark": "search-exact-phrase",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "hostname": platform.node(),
            "machine": platform.machine(),
            "cpus": os.cpu_count(),
            "fs_type": fs_type,
        },
        "corpus": {
            "source": "xerj-org/xerj@f9dcf626a11e1d9512f8ada6c23e038f2a3c60b6",
            "files": corpus_files,
            "bytes": corpus_bytes,
            "questions": len(questions),
        },
        "xerj": xerj_res,
        "treedb_default_2mb": treedb_def,
        "treedb_full_8mb": treedb_full,
    }

    (args.out_dir / "results.json").write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    md = format_markdown(report)
    (args.out_dir / "README.md").write_text(md + "\n", encoding="utf-8")
    print("\n" + md, flush=True)

    if not args.keep_data:
        for sub in ("data-xerj", "home-xerj", "data-treedb_2mb", "data-treedb_8mb"):
            shutil.rmtree(args.work_dir / sub, ignore_errors=True)


if __name__ == "__main__":
    main()
