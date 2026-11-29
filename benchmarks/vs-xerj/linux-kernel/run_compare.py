#!/usr/bin/env python3
"""Parameterized Head-to-Head Benchmark Runner for Bench Nodes 4 & 5:
TreeDB WAL-on (`treedb-repo-mcp --durability-profile command_wal_durable`) vs
XERJ (`v1.0.0-rc.105`) on pinned `torvalds/linux` (`v6.12`).

Tiers:
  - featherweight: mm/, kernel/sched/, Documentation/mm/ (7.08 MiB, 284 files on v6.12)
  - welterweight:  kernel/, mm/, fs/, net/, include/, Documentation/ (~183 MiB, ~21.6k files)
  - heavyweight:   full torvalds/linux v6.12 (~1.5 GiB, ~86.7k files)

Rounds:
  1. Weigh-In: cold ingest wall time & MiB/s, durable disk (WAL-excl & WAL-incl),
     peak ingest RSS (VmHWM), cold restart time, indexed-vs-skipped file audit.
  2. Block-Max WAND Showdown: high-DF C multi-term queries + exact phrase & slop
     queries, cold & warm p50/p95/p99 + QPS at concurrency c=1, 8, 32.
  3. Filtered Hybrid Trap: shared local GPU BAAI/bge-m3 (1024d, 8192 max tokens,
     chunk-size 3000); unfiltered vs positive-filter scopes (top_dir="mm",
     sub_dir="kernel/sched", ext="c") latency + Recall@10/MRR@10.
     (--skip-round3 skips Round 3 on Heavyweight when GPU budget gate applies.)
  4. Live Kernel Patch: replay 100 real consecutive git commits while a background
     reader queries every 100 ms; freshness SLA (fsnotify on TreeDB vs incremental
     `xerj autoindex` on XERJ), read p50/p99 under concurrent writes, post-churn disk.
  5. Kernel Archaeology Quality: curated ground-truth questions across symbol
     definitions (xerj def vs treedb search_code/phrase_search), BUG/WARN traces,
     and conceptual cross-file flows; MRR@10, Recall@5, Recall@10, context bytes.
"""

from __future__ import annotations

import argparse
import concurrent.futures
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


TIERS: dict[str, list[str] | None] = {
    "featherweight": ["mm", "kernel/sched", "Documentation/mm"],
    "welterweight": ["kernel", "mm", "fs", "net", "include", "Documentation"],
    "heavyweight": None,  # full tree
}

ROUND2_HIGH_DF_QUERIES = [
    "struct folio page lock",
    "rcu_read_lock spin_lock_irqsave",
    "task_struct sched_entity rq",
    "alloc_pages gfp_mask zone",
    "vm_area_struct mmap_lock pte",
    "cfs_rq vruntime sched_fair",
    "lruvec shrink_folio_list reclaim",
    "memory cgroup mem_cgroup charge",
    "page_fault handle_mm_fault pmd",
    "kswapd watermark balance_pgdat",
]

ROUND2_PHRASE_QUERIES = [
    {"phrase": "out of memory", "slop": 0},
    {"phrase": "page table walk", "slop": 0},
    {"phrase": "scheduling while atomic", "slop": 0},
    {"phrase": "folio lock", "slop": 1},
    {"phrase": "memory reclaim", "slop": 1},
]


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


def treedb_disk_breakdown(data_dir: Path) -> dict[str, Any]:
    total = du_bytes(data_dir)
    wal_excl = du_bytes(
        data_dir,
        exclude_fn=lambda p, is_dir: (is_dir and p.name == "wal")
        or (not is_dir and (p.name.startswith("commit-") or p.name.endswith(".wal"))),
    )
    return {
        "total_bytes": total,
        "total_mib": round(total / (1024 * 1024), 2),
        "wal_excl_bytes": wal_excl,
        "wal_excl_mib": round(wal_excl / (1024 * 1024), 2),
        "wal_bytes": total - wal_excl,
    }


def xerj_disk_breakdown(data_dir: Path, state_dir: Path) -> dict[str, Any]:
    total = du_bytes(data_dir)
    wal_excl = du_bytes(
        data_dir,
        exclude_fn=lambda p, is_dir: (not is_dir and (p.suffix in (".wal", ".tlog") or p.name.startswith("translog"))),
    )
    state_b = du_bytes(state_dir)
    return {
        "total_bytes": total,
        "total_mib": round(total / (1024 * 1024), 2),
        "wal_excl_bytes": wal_excl,
        "wal_excl_mib": round(wal_excl / (1024 * 1024), 2),
        "state_bytes": state_b,
        "state_mib": round(state_b / (1024 * 1024), 2),
    }


def read_proc_rss_kb(pid: int) -> tuple[int, int]:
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


def http_json(url: str, body: dict[str, Any] | None = None, timeout: float = 60.0) -> tuple[int, Any, float]:
    data = None if body is None else json.dumps(body).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=data,
        headers={"Content-Type": "application/json"} if data is not None else {},
        method="POST" if data is not None else "GET",
    )
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            dt = (time.perf_counter() - t0) * 1000.0
            return resp.status, json.loads(raw) if raw else {}, dt
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        dt = (time.perf_counter() - t0) * 1000.0
        try:
            parsed = json.loads(raw)
        except Exception:
            parsed = {"raw": raw}
        return e.code, parsed, dt


def wait_http_ok(url: str, timeout_s: float = 60.0) -> float:
    t0 = time.perf_counter()
    deadline = t0 + timeout_s
    while time.perf_counter() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2.0) as resp:
                if 200 <= resp.status < 300:
                    return time.perf_counter() - t0
        except Exception:
            pass
        time.sleep(0.05)
    raise RuntimeError(f"Timed out waiting for {url}")


def terminate_proc(proc: subprocess.Popen | None) -> None:
    if proc is None or proc.poll() is not None:
        return
    try:
        proc.terminate()
        proc.wait(timeout=15)
    except Exception:
        try:
            proc.kill()
            proc.wait(timeout=5)
        except Exception:
            pass


def materialize_tier_corpus(linux_repo: Path, tier: str, dest: Path) -> dict[str, Any]:
    """Copy pinned tier directories from linux_repo into a clean directory."""
    if dest.exists():
        shutil.rmtree(dest)
    dest.mkdir(parents=True, exist_ok=True)
    subdirs = TIERS[tier]
    files = 0
    total_bytes = 0
    if subdirs is None:
        # Heavyweight: copy all tracked files via git archive (excludes .git cleanly).
        p1 = subprocess.Popen(["git", "-C", str(linux_repo), "archive", "HEAD"], stdout=subprocess.PIPE)
        p2 = subprocess.Popen(["tar", "-x", "-C", str(dest)], stdin=p1.stdout)
        assert p1.stdout is not None
        p1.stdout.close()
        rc2 = p2.wait()
        rc1 = p1.wait()
        if rc1 != 0 or rc2 != 0:
            raise RuntimeError(f"git archive failed rc1={rc1} rc2={rc2}")
    else:
        for sd in subdirs:
            src = linux_repo / sd
            if not src.exists():
                raise RuntimeError(f"missing tier subdir {src}")
            dst = dest / sd
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copytree(src, dst, symlinks=False, ignore_dangling_symlinks=True)
    for dp, _, fns in os.walk(dest):
        for fn in fns:
            p = Path(dp) / fn
            if p.is_file() and not p.is_symlink():
                files += 1
                total_bytes += p.stat().st_size
    head_sha = subprocess.check_output(["git", "-C", str(linux_repo), "rev-parse", "HEAD"], text=True).strip()
    return {
        "tier": tier,
        "head_sha": head_sha,
        "subdirs": subdirs if subdirs is not None else ["<full-tree>"],
        "files": files,
        "bytes": total_bytes,
        "mib": round(total_bytes / (1024 * 1024), 2),
    }


def mcp_call(url: str, tool_name: str, arguments: dict[str, Any], req_id: int = 1, timeout: float = 60.0) -> tuple[dict[str, Any], float]:
    status, resp, dt = http_json(
        url,
        {
            "jsonrpc": "2.0",
            "id": req_id,
            "method": "tools/call",
            "params": {"name": tool_name, "arguments": arguments},
        },
        timeout=timeout,
    )
    if status != 200 or resp.get("error"):
        raise RuntimeError(f"MCP {tool_name} failed status={status} resp={resp}")
    content = resp.get("result", {}).get("content", [])
    if content and isinstance(content[0], dict) and "text" in content[0]:
        return json.loads(content[0]["text"]), dt
    return resp.get("result", {}), dt


def get_embed_stats(embed_url: str) -> dict[str, Any]:
    base = embed_url.rstrip("/")
    if base.endswith("/v1"):
        base = base[:-3]
    _, data, _ = http_json(base + "/health", None, timeout=10.0)
    return data if isinstance(data, dict) else {}


def start_xerj_server(
    xerj_bin: Path,
    data_dir: Path,
    state_dir: Path,
    port: int,
    log_path: Path,
    embed_url: str | None = None,
    embed_model: str | None = None,
    max_mem_mb: int = 4096,
) -> tuple[subprocess.Popen, float]:
    data_dir.mkdir(parents=True, exist_ok=True)
    state_dir.mkdir(parents=True, exist_ok=True)
    env = os.environ.copy()
    env["XERJ_DISABLE_FEEDBACK"] = "true"
    env["XERJ_NO_AUTOSTART"] = "1"
    env["HOME"] = str(state_dir)
    env["XERJ_STATE_DIR"] = str(state_dir)
    env["XERJ_MAX_PROCESS_MEMORY_MB"] = str(max_mem_mb)
    cmd = [str(xerj_bin), "--insecure", "--data-dir", str(data_dir), "--port", str(port), "--disable-feedback"]
    if embed_url and embed_model:
        endpoint = embed_url.rstrip("/")
        if not endpoint.endswith("/embeddings"):
            endpoint = f"{endpoint}/embeddings"
        cfg_path = state_dir / f"xerj-embed-{port}.toml"
        cfg_path.write_text(
            f'[embedding]\nmode = "proxy"\ndefault_endpoint = "{endpoint}"\ndefault_model = "{embed_model}"\n',
            encoding="utf-8",
        )
        cmd.extend(["--config", str(cfg_path), "--embed-mode", "proxy"])
    else:
        cmd.extend(["--embed-mode", "lexical"])
    with log_path.open("ab") as log_f:
        proc = subprocess.Popen(cmd, stdout=log_f, stderr=subprocess.STDOUT, env=env)
    try:
        boot_s = wait_http_ok(f"http://127.0.0.1:{port}/_cluster/health", timeout_s=90.0)
    except Exception:
        terminate_proc(proc)
        raise
    return proc, round(boot_s, 3)


def run_xerj_autoindex(
    xerj_bin: Path,
    corpus_dir: Path,
    state_dir: Path,
    port: int,
    prefix: str = "ax",
    embed: bool = False,
) -> tuple[int, float, str]:
    env = os.environ.copy()
    env["XERJ_DISABLE_FEEDBACK"] = "true"
    env["XERJ_NO_AUTOSTART"] = "1"
    env["HOME"] = str(state_dir)
    env["XERJ_STATE_DIR"] = str(state_dir)
    cmd = [
        str(xerj_bin),
        "autoindex",
        "--url",
        f"http://127.0.0.1:{port}",
        "--prefix",
        prefix,
        "--progress",
        "none",
        str(corpus_dir),
    ]
    t0 = time.perf_counter()
    p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env)
    dt = time.perf_counter() - t0
    if p.returncode not in (0, 3):
        raise RuntimeError(f"xerj autoindex failed rc={p.returncode}:\n{p.stdout[-1500:]}")
    return p.returncode, round(dt, 3), p.stdout


def xerj_indices_summary(port: int, prefix: str = "ax") -> dict[str, Any]:
    _, data, _ = http_json(f"http://127.0.0.1:{port}/_cat/indices/{prefix}-*?format=json", None)
    docs = 0
    indices = []
    if isinstance(data, list):
        for row in data:
            idx = row.get("index", "")
            indices.append(idx)
            try:
                docs += int(row.get("docs.count") or 0)
            except Exception:
                pass
    return {"indices": indices, "docs_count": docs}


def start_treedb_daemon(
    treedb_bin: Path,
    repo_dir: Path,
    data_dir: Path,
    port: int,
    log_path: Path,
    embed_url: str | None = None,
    embed_model: str | None = None,
    watch: bool = False,
    max_file_bytes: int = 8 * 1024 * 1024,
) -> tuple[subprocess.Popen, float]:
    sock_path = data_dir / "mcp.sock"
    cmd = [
        str(treedb_bin),
        "daemon",
        "--repo",
        str(repo_dir),
        "--data-dir",
        str(data_dir),
        "--http",
        f"127.0.0.1:{port}",
        "--socket",
        str(sock_path),
        "--durability-profile",
        "command_wal_durable",
        "--no-github",
        "--git-poll",
        "0s",
        "--maintain-interval",
        "0s",
        "--skip-initial-sync",
        "--max-file-bytes",
        str(max_file_bytes),
    ]
    if not watch:
        cmd.append("--no-watch")
    else:
        cmd.extend(["--watch-debounce", "50ms"])
    if embed_url and embed_model:
        cmd.extend([
            "--embed-provider",
            "openai_compat",
            "--embed-url",
            embed_url,
            "--embed-model",
            embed_model,
            "--embed-dims",
            "1024",
            "--embed-max-tokens",
            "8192",
            "--embed-encoding-format",
            "base64",
            "--embed-vector-mode",
            "quantized_rerank",
            "--chunk-size",
            "3000",
        ])
    with log_path.open("ab") as log_f:
        proc = subprocess.Popen(cmd, stdout=log_f, stderr=subprocess.STDOUT)
    try:
        boot_s = wait_http_ok(f"http://127.0.0.1:{port}/health", timeout_s=60.0)
        # Initialize MCP session once
        http_json(
            f"http://127.0.0.1:{port}/mcp",
            {"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": {"protocolVersion": "2025-03-26"}},
        )
    except Exception:
        terminate_proc(proc)
        raise
    return proc, round(boot_s, 3)


def run_treedb_sync(
    treedb_bin: Path,
    repo_dir: Path,
    data_dir: Path,
    embed_url: str | None = None,
    embed_model: str | None = None,
    max_file_bytes: int = 8 * 1024 * 1024,
) -> tuple[dict[str, Any], float, float]:
    cmd = [
        str(treedb_bin),
        "sync",
        "--repo",
        str(repo_dir),
        "--data-dir",
        str(data_dir),
        "--durability-profile",
        "command_wal_durable",
        "--no-github",
        "--max-file-bytes",
        str(max_file_bytes),
    ]
    if embed_url and embed_model:
        cmd.extend([
            "--embed-provider",
            "openai_compat",
            "--embed-url",
            embed_url,
            "--embed-model",
            embed_model,
            "--embed-dims",
            "1024",
            "--embed-max-tokens",
            "8192",
            "--embed-encoding-format",
            "base64",
            "--embed-vector-mode",
            "quantized_rerank",
            "--chunk-size",
            "3000",
        ])
    t0 = time.perf_counter()
    proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    mon = PeakRSSMonitor([proc.pid])
    mon.start()
    out, _ = proc.communicate()
    _, peak_hwm_mb = mon.stop()
    dt = time.perf_counter() - t0
    if proc.returncode != 0:
        raise RuntimeError(f"treedb sync failed rc={proc.returncode}:\n{out}")
    # Parse [sync] repo complete log line + trailing StatusReport JSON
    parsed: dict[str, Any] = {}
    idx = out.rfind("\n{")
    raw_json = out[idx + 1 :] if idx >= 0 else out
    try:
        parsed = json.loads(raw_json)
    except Exception:
        parsed = {"raw": out[-1000:]}
    repo_parsed: dict[str, int] = {}
    for line in out.splitlines():
        if "[sync] repo complete" in line:
            for tok in line.split():
                if "=" in tok:
                    k, v = tok.split("=", 1)
                    if k in ("seen", "indexed", "unchanged", "deleted", "skipped", "chunks"):
                        try:
                            repo_parsed[k] = int(v)
                        except ValueError:
                            pass
    if repo_parsed:
        parsed["repo_sync_log"] = repo_parsed
    return parsed, round(dt, 3), peak_hwm_mb


def run_concurrency_sweep(query_fn, items: list[Any], concurrencies: list[int] = [1, 8, 32], rounds_per_c: int = 3) -> dict[str, Any]:
    res: dict[str, Any] = {}
    for c in concurrencies:
        batch = items * rounds_per_c
        t0 = time.perf_counter()
        latencies: list[float] = []
        errors = 0
        if c == 1:
            for item in batch:
                try:
                    latencies.append(query_fn(item))
                except Exception:
                    errors += 1
        else:
            with concurrent.futures.ThreadPoolExecutor(max_workers=c) as ex:
                futs = [ex.submit(query_fn, item) for item in batch]
                for f in concurrent.futures.as_completed(futs):
                    try:
                        latencies.append(f.result())
                    except Exception:
                        errors += 1
        wall = time.perf_counter() - t0
        stats = summarize_latencies(latencies)
        stats["qps"] = round(len(latencies) / wall, 2) if wall > 0 else 0.0
        stats["wall_s"] = round(wall, 3)
        stats["errors"] = errors
        res[f"c{c}"] = stats
    return res


def normalize_hit_path(path: str, corpus_dir: Path) -> str:
    p = path.replace("\\", "/")
    root_s = str(corpus_dir.resolve()).replace("\\", "/").rstrip("/") + "/"
    if p.startswith(root_s):
        p = p[len(root_s) :]
    p = p.lstrip("./")
    return p


def extract_xerj_paths_and_bytes(resp: dict[str, Any], corpus_dir: Path) -> tuple[list[str], int]:
    paths: list[str] = []
    seen: set[str] = set()
    ctx_bytes = 0
    hits = resp.get("hits", {}).get("hits", []) if isinstance(resp, dict) else []
    for h in hits:
        src = h.get("_source", {}) if isinstance(h, dict) else {}
        ctx_bytes += len(json.dumps(src, ensure_ascii=False).encode("utf-8"))
        cand = src.get("ax_path") or src.get("path") or src.get("file") or src.get("rel_path") or src.get("source_path") or h.get("_id", "")
        norm = normalize_hit_path(str(cand), corpus_dir)
        # Strip trailing chunk suffix like ::0 or #0 if present
        for sep in ("::", "#"):
            if sep in norm:
                norm = norm.split(sep, 1)[0]
        if norm and norm not in seen:
            seen.add(norm)
            paths.append(norm)
    return paths, ctx_bytes


def score_ranking(ranked_paths: list[str], expected_files: list[str]) -> tuple[float, float, float]:
    """Return (mrr@10, recall@5, recall@10) against expected_files."""
    exp_set = set(expected_files)
    top10 = ranked_paths[:10]
    top5 = ranked_paths[:5]
    mrr = 0.0
    for i, p in enumerate(top10, start=1):
        if any(p == e or p.endswith("/" + e) for e in exp_set):
            mrr = 1.0 / i
            break
    r5 = 1.0 if any(any(p == e or p.endswith("/" + e) for e in exp_set) for p in top5) else 0.0
    r10 = 1.0 if any(any(p == e or p.endswith("/" + e) for e in exp_set) for p in top10) else 0.0
    return mrr, r5, r10


def eval_questions_treedb(
    mcp_url: str,
    questions: list[dict[str, Any]],
    mode: str = "lexical",
    scope_filter: dict[str, Any] | None = None,
) -> dict[str, Any]:
    latencies: list[float] = []
    server_ms: list[float] = []
    ctx_bytes_list: list[int] = []
    errors_429 = 0
    first_429_reason = ""
    by_cat: dict[str, list[tuple[float, float, float]]] = {}
    all_scores: list[tuple[float, float, float]] = []
    for i, q in enumerate(questions):
        cat = q.get("category", "general")
        use_phrase = (mode == "lexical" and q.get("prefer_phrase", False) and scope_filter is None)
        if use_phrase:
            args = {"phrase": q["query"], "collection": "repo", "top_k": 10, "max_per_parent": 1}
            res, dt = mcp_call(mcp_url, "phrase_search", args, req_id=1000 + i)
        else:
            args = {"query": q["query"], "mode": mode, "top_k": 10, "max_chunks_per_file": 1}
            if scope_filter:
                args.update(scope_filter)
            res, dt = mcp_call(mcp_url, "search_code", args, req_id=1000 + i)
        latencies.append(dt)
        if "elapsed_ms" in res:
            server_ms.append(float(res["elapsed_ms"]))
        hits = res.get("hits", [])
        ctx_bytes_list.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
        paths = [str(h.get("path", "")) for h in hits if h.get("path")]
        sc = score_ranking(paths, q["expected_files"])
        all_scores.append(sc)
        by_cat.setdefault(cat, []).append(sc)
    def agg(scs):
        if not scs:
            return {"n": 0, "mrr10": 0.0, "recall5": 0.0, "recall10": 0.0}
        return {
            "n": len(scs),
            "mrr10": round(statistics.fmean(s[0] for s in scs), 4),
            "recall5": round(statistics.fmean(s[1] for s in scs), 4),
            "recall10": round(statistics.fmean(s[2] for s in scs), 4),
        }
    res_out: dict[str, Any] = {
        "overall": agg(all_scores),
        "by_category": {k: agg(v) for k, v in sorted(by_cat.items())},
        "e2e_latency": summarize_latencies(latencies),
        "server_latency": summarize_latencies(server_ms),
        "mean_context_bytes": round(statistics.fmean(ctx_bytes_list), 1) if ctx_bytes_list else 0.0,
    }
    if errors_429:
        res_out["errors_429"] = errors_429
        res_out["first_429_reason"] = first_429_reason
    return res_out


def eval_questions_xerj(
    xerj_bin: Path,
    port: int,
    corpus_dir: Path,
    state_dir: Path,
    questions: list[dict[str, Any]],
    mode: str = "lexical",
    scope_filter: dict[str, Any] | None = None,
    use_def_for_symbols: bool = False,
) -> dict[str, Any]:
    env = os.environ.copy()
    env["XERJ_DISABLE_FEEDBACK"] = "true"
    env["XERJ_NO_AUTOSTART"] = "1"
    env["HOME"] = str(state_dir)
    env["XERJ_STATE_DIR"] = str(state_dir)
    latencies: list[float] = []
    server_ms: list[float] = []
    ctx_bytes_list: list[int] = []
    errors_429 = 0
    first_429_reason = ""
    by_cat: dict[str, list[tuple[float, float, float]]] = {}
    all_scores: list[tuple[float, float, float]] = []
    for q in questions:
        cat = q.get("category", "general")
        if use_def_for_symbols and cat == "symbol_def" and mode == "lexical" and scope_filter is None:
            t0 = time.perf_counter()
            p = subprocess.run(
                [str(xerj_bin), "def", "--url", f"http://127.0.0.1:{port}", "--prefix", "ax", "-k", "10", "--json", q["query"]],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                env=env,
            )
            dt = (time.perf_counter() - t0) * 1000.0
            latencies.append(dt)
            try:
                parsed = json.loads(p.stdout)
            except Exception:
                parsed = {}
            if isinstance(parsed, dict) and "took" in parsed:
                server_ms.append(float(parsed["took"]))
            paths, cb = extract_xerj_paths_and_bytes(parsed, corpus_dir)
            # Also support xerj def array/definitions format if returned
            if not paths and isinstance(parsed, dict):
                defs = parsed.get("definitions") or parsed.get("results") or []
                if isinstance(defs, list):
                    cb = len(json.dumps(defs, ensure_ascii=False).encode("utf-8"))
                    for d in defs:
                        cand = d.get("path") or d.get("file") or ""
                        norm = normalize_hit_path(str(cand), corpus_dir)
                        if norm and norm not in paths:
                            paths.append(norm)
            ctx_bytes_list.append(cb)
        else:
            if mode == "hybrid":
                bm_clause: dict[str, Any] = {"simple_query_string": {"query": q["query"], "fields": ["*"], "lenient": True}}
                sem_clause: dict[str, Any] = {"semantic": {"field": "body", "query": q["query"]}}
                if scope_filter:
                    filters: list[dict[str, Any]] = []
                    if "top_dir" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"{scope_filter['top_dir']}/*"}})
                    if "sub_dir" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"{scope_filter['sub_dir']}/*"}})
                    if "ext" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"*.{scope_filter['ext']}"}})
                    q_body: dict[str, Any] = {
                        "query": {
                            "hybrid": {
                                "queries": [
                                    {"query": {"bool": {"must": [bm_clause], "filter": filters}}},
                                    {"query": {"bool": {"must": [sem_clause], "filter": filters}}},
                                ],
                                "fusion": "rrf",
                            }
                        },
                        "size": 25,
                    }
                else:
                    q_body = {
                        "query": {
                            "hybrid": {
                                "queries": [
                                    {"query": bm_clause},
                                    {"query": sem_clause},
                                ],
                                "fusion": "rrf",
                            }
                        },
                        "size": 25,
                    }
            else:
                q_str = f"\"{q['query']}\"" if (q.get("prefer_phrase", False) and scope_filter is None) else q["query"]
                base_q: dict[str, Any] = {"simple_query_string": {"query": q_str, "fields": ["*"], "lenient": True}}
                if scope_filter:
                    filters = []
                    if "top_dir" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"{scope_filter['top_dir']}/*"}})
                    if "sub_dir" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"{scope_filter['sub_dir']}/*"}})
                    if "ext" in scope_filter:
                        filters.append({"wildcard": {"ax_path": f"*.{scope_filter['ext']}"}})
                    q_body = {"query": {"bool": {"must": [base_q], "filter": filters}}, "size": 25}
                else:
                    q_body = {"query": base_q, "size": 25}
            status, parsed, dt = http_json(f"http://127.0.0.1:{port}/ax-*/_search?request_cache=false&strict_unknown_fields=false", q_body)
            if status == 429:
                errors_429 += 1
                if not first_429_reason:
                    first_429_reason = str(parsed)[:300]
            elif status != 200:
                raise RuntimeError(f"xerj {mode} search failed status={status} scope={scope_filter} resp={str(parsed)[:400]}")
            latencies.append(dt)
            if status == 200 and isinstance(parsed, dict):
                if "took" in parsed:
                    server_ms.append(float(parsed["took"]))
                paths, cb = extract_xerj_paths_and_bytes(parsed, corpus_dir)
                # Honest client-side filter enforcement fallback if wildcard missed field name
                if scope_filter and not paths:
                    _, unfilt, _ = http_json(
                        f"http://127.0.0.1:{port}/ax-*/_search?request_cache=false",
                        {"query": {"simple_query_string": {"query": q["query"], "fields": ["*"], "lenient": True}}, "size": 50},
                    )
                    raw_paths, cb = extract_xerj_paths_and_bytes(unfilt, corpus_dir)
                    paths = [
                        p for p in raw_paths
                        if (not scope_filter.get("top_dir") or p.startswith(scope_filter["top_dir"] + "/"))
                        and (not scope_filter.get("sub_dir") or p.startswith(scope_filter["sub_dir"] + "/"))
                        and (not scope_filter.get("ext") or p.endswith("." + scope_filter["ext"]))
                    ]
                ctx_bytes_list.append(cb)
            else:
                paths = []
                ctx_bytes_list.append(0)
        sc = score_ranking(paths, q["expected_files"])
        all_scores.append(sc)
        by_cat.setdefault(cat, []).append(sc)
    def agg(scs):
        if not scs:
            return {"n": 0, "mrr10": 0.0, "recall5": 0.0, "recall10": 0.0}
        return {
            "n": len(scs),
            "mrr10": round(statistics.fmean(s[0] for s in scs), 4),
            "recall5": round(statistics.fmean(s[1] for s in scs), 4),
            "recall10": round(statistics.fmean(s[2] for s in scs), 4),
        }
    res_out: dict[str, Any] = {
        "overall": agg(all_scores),
        "by_category": {k: agg(v) for k, v in sorted(by_cat.items())},
        "e2e_latency": summarize_latencies(latencies),
        "server_latency": summarize_latencies(server_ms),
        "mean_context_bytes": round(statistics.fmean(ctx_bytes_list), 1) if ctx_bytes_list else 0.0,
    }
    if errors_429:
        res_out["errors_429"] = errors_429
        res_out["first_429_reason"] = first_429_reason
    return res_out


def extract_100_commits(linux_repo: Path, tier: str) -> list[dict[str, Any]]:
    """Return 100 real consecutive commits touching the tier's subdirs (oldest -> newest)."""
    subdirs = TIERS[tier]
    cmd = ["git", "-C", str(linux_repo), "log", "-n", "100", "--reverse", "--pretty=format:%H|%s"]
    if subdirs is not None:
        cmd.append("--")
        cmd.extend(subdirs)
    lines = [ln for ln in subprocess.check_output(cmd, text=True).splitlines() if ln.strip()]
    commits = []
    for ln in lines:
        sha, subj = ln.split("|", 1)
        files = [
            f.strip()
            for f in subprocess.check_output(
                ["git", "-C", str(linux_repo), "diff-tree", "--no-commit-id", "--name-only", "-r", sha],
                text=True,
            ).splitlines()
            if f.strip()
        ]
        if subdirs is not None:
            files = [f for f in files if any(f.startswith(sd + "/") for sd in subdirs)]
        commits.append({"sha": sha, "subject": subj, "files": files})
    return commits


def run_round4_live_patch(
    engine: str,
    linux_repo: Path,
    base_corpus: Path,
    tier: str,
    commits: list[dict[str, Any]],
    treedb_bin: Path,
    xerj_bin: Path,
    work_dir: Path,
    port: int,
    xerj_max_mem_mb: int = 4096,
) -> dict[str, Any]:
    """Replay up to 100 real consecutive kernel commits onto a working copy while
    a background reader queries every 100 ms; measure freshness SLA, read p50/p99
    under writes, and post-churn disk before vs after maintenance."""
    r4_dir = work_dir / f"r4-{engine}"
    if r4_dir.exists():
        shutil.rmtree(r4_dir)
    r4_dir.mkdir(parents=True)
    live_repo = r4_dir / "repo"
    shutil.copytree(base_corpus, live_repo, symlinks=False)

    data_dir = r4_dir / "data"
    state_dir = r4_dir / "state"
    log_path = r4_dir / f"{engine}.log"

    # Initial ingest of base corpus + background reader wrapped in try...finally
    proc: subprocess.Popen | None = None
    stop_reader = threading.Event()
    reader_thread: threading.Thread | None = None
    read_latencies: list[float] = []
    read_errors = 0
    freshness_ms: list[float] = []
    freshness_timeouts = 0
    applied_commits = 0
    maint_status: int | None = None

    try:
        if engine == "treedb":
            run_treedb_sync(treedb_bin, live_repo, data_dir)
            pre_disk = treedb_disk_breakdown(data_dir)
            proc, _ = start_treedb_daemon(treedb_bin, live_repo, data_dir, port, log_path, watch=True)
            # Allow fsnotify watcher to finish arming all directory watches
            time.sleep(1.0)
        else:
            proc, _ = start_xerj_server(xerj_bin, data_dir, state_dir, port, log_path, max_mem_mb=xerj_max_mem_mb)
            run_xerj_autoindex(xerj_bin, live_repo, state_dir, port, prefix="ax", embed=False)
            pre_disk = xerj_disk_breakdown(data_dir, state_dir)

        def bg_reader():
            nonlocal read_errors
            idx = 0
            while not stop_reader.is_set():
                q = ROUND2_HIGH_DF_QUERIES[idx % len(ROUND2_HIGH_DF_QUERIES)]
                idx += 1
                try:
                    if engine == "treedb":
                        _, dt = mcp_call(f"http://127.0.0.1:{port}/mcp", "search_code", {"query": q, "top_k": 10}, req_id=5000 + idx)
                    else:
                        status, _, dt = http_json(
                            f"http://127.0.0.1:{port}/ax-*/_search?request_cache=false",
                            {"query": {"simple_query_string": {"query": q, "fields": ["*"], "lenient": True}}, "size": 10},
                        )
                        if status != 200:
                            raise RuntimeError(f"status={status}")
                    read_latencies.append(dt)
                except Exception:
                    read_errors += 1
                stop_reader.wait(0.1)

        reader_thread = threading.Thread(target=bg_reader, daemon=True)
        reader_thread.start()

        t_replay0 = time.perf_counter()

        # Probe freshness on 10 evenly spaced commits (plus apply all 100 real file patches)
        probe_indices = set(range(9, len(commits), max(1, len(commits) // 10)))
        if commits:
            probe_indices.add(len(commits) - 1)

        for ci, c in enumerate(commits):
            touched_target: Path | None = None
            for rel in c["files"][:6]:
                p_show = subprocess.run(
                    ["git", "-C", str(linux_repo), "show", f"{c['sha']}:{rel}"],
                    stdout=subprocess.PIPE,
                    stderr=subprocess.DEVNULL,
                )
                dst = live_repo / rel
                if p_show.returncode == 0:
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    dst.write_bytes(p_show.stdout)
                    if touched_target is None and dst.suffix in (".c", ".h", ".rst"):
                        touched_target = dst
            if touched_target is None:
                cands = list(live_repo.rglob("*.c"))
                if cands:
                    touched_target = cands[ci % len(cands)]
            applied_commits += 1

            if ci in probe_indices and touched_target is not None:
                sentinel = f"kernel_patch_probe_{tier}_{ci:03d}_{c['sha'][:8]}"
                with touched_target.open("ab") as f:
                    f.write(f"\n/* {sentinel} */\n".encode("utf-8"))
                t_write = time.perf_counter()
                if engine == "xerj":
                    run_xerj_autoindex(xerj_bin, live_repo, state_dir, port, prefix="ax", embed=False)
                deadline = t_write + 20.0
                found = False
                while time.perf_counter() < deadline:
                    try:
                        if engine == "treedb":
                            res, _ = mcp_call(f"http://127.0.0.1:{port}/mcp", "search_code", {"query": sentinel, "top_k": 5}, req_id=9000 + ci)
                            if res.get("hits"):
                                found = True
                                break
                        else:
                            status, parsed, _ = http_json(
                                f"http://127.0.0.1:{port}/ax-*/_search?request_cache=false",
                                {"query": {"simple_query_string": {"query": sentinel, "fields": ["*"], "lenient": True}}, "size": 5},
                            )
                            if status == 200 and parsed.get("hits", {}).get("hits"):
                                found = True
                                break
                    except Exception:
                        pass
                    time.sleep(0.05)
                if found:
                    freshness_ms.append((time.perf_counter() - t_write) * 1000.0)
                else:
                    freshness_timeouts += 1
            elif engine == "treedb":
                time.sleep(0.02)

        if engine == "xerj":
            run_xerj_autoindex(xerj_bin, live_repo, state_dir, port, prefix="ax", embed=False)
        else:
            time.sleep(0.5)

        replay_wall_s = round(time.perf_counter() - t_replay0, 3)
        stop_reader.set()
        reader_thread.join(timeout=5.0)
        reader_thread = None

        if engine == "treedb":
            post_churn_pre_maint = treedb_disk_breakdown(data_dir)
            t_m0 = time.perf_counter()
            try:
                mcp_call(f"http://127.0.0.1:{port}/mcp", "sync_now", {"repo": False, "github": False, "maintain": True}, req_id=9999, timeout=900.0)
                maint_status = 200
            except Exception as exc:
                print(f"[kernel:{tier}] WARN treedb maintain error: {exc}", flush=True)
                maint_status = 504
            maint_s = round(time.perf_counter() - t_m0, 3)
            post_maint = treedb_disk_breakdown(data_dir)
        else:
            post_churn_pre_maint = xerj_disk_breakdown(data_dir, state_dir)
            t_m0 = time.perf_counter()
            try:
                fm_status, _, _ = http_json(f"http://127.0.0.1:{port}/ax-*/_forcemerge?max_num_segments=1", {}, timeout=900.0)
                maint_status = fm_status
            except Exception as exc:
                print(f"[kernel:{tier}] WARN xerj forcemerge error: {exc}", flush=True)
                maint_status = 504
            maint_s = round(time.perf_counter() - t_m0, 3)
            post_maint = xerj_disk_breakdown(data_dir, state_dir)
    finally:
        stop_reader.set()
        if reader_thread is not None:
            reader_thread.join(timeout=5.0)
        terminate_proc(proc)
        shutil.rmtree(r4_dir, ignore_errors=True)
    return {
        "commits_replayed": applied_commits,
        "replay_wall_s": replay_wall_s,
        "freshness_mechanism": "live fsnotify watcher" if engine == "treedb" else "incremental xerj autoindex re-run (local watch unsupported)",
        "freshness_ms": summarize_latencies(freshness_ms),
        "freshness_timeouts": freshness_timeouts,
        "concurrent_reads": summarize_latencies(read_latencies),
        "concurrent_read_errors": read_errors,
        "disk_pre_churn": pre_disk,
        "disk_post_churn_pre_maint": post_churn_pre_maint,
        "maintain_or_forcemerge_s": maint_s,
        "maintain_or_forcemerge_http_status": maint_status,
        "disk_post_maint": post_maint,
    }


def format_markdown(rep: dict[str, Any]) -> str:
    tier = rep["corpus"]["tier"]
    lines = [
        f"# Kernel Gauntlet ({tier.title()}): `torvalds/linux` `{rep['corpus']['head_sha'][:12]}` (`v6.12`)",
        "",
        f"- **Host:** `{rep['host']['hostname']}` ({rep['host']['machine']}, {rep['host']['cpus']} CPUs, `{rep['host']['fs_type']}`)",
        f"- **Corpus:** `{tier}` ({rep['corpus']['files']:,} files, {rep['corpus']['mib']} MiB, subdirs: `{', '.join(rep['corpus']['subdirs'])}`)",
        f"- **TreeDB:** WAL-on (`--durability-profile command_wal_durable`), live HTTP MCP",
        f"- **XERJ:** `v1.0.0-rc.105`, default lexical + shared GPU `BAAI/bge-m3` proxy",
        "",
        "## Round 1 — Weigh-In (Lexical Ingest, Disk & Lifecycle)",
        "",
        "| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (`command_wal_durable`) |",
        "| --- | ---: | ---: |",
    ]
    r1x, r1t = rep["round1"]["xerj"], rep["round1"]["treedb"]
    c_mib = rep["corpus"]["mib"]
    lines.extend([
        f"| Cold ingest wall time | {r1x['ingest_s']} s ({round(c_mib / r1x['ingest_s'], 2) if r1x['ingest_s'] else 0} MiB/s) | {r1t['ingest_s']} s ({round(c_mib / r1t['ingest_s'], 2) if r1t['ingest_s'] else 0} MiB/s) |",
        f"| Indexed / skipped | {r1x['docs_count']:,} docs ({len(r1x['indices'])} indices, rc={r1x['autoindex_rc']}) | {r1t['files_indexed']:,} files / {r1t['chunks_indexed']:,} chunks ({r1t['files_skipped']:,} skipped) |",
        f"| Durable disk (WAL-excl) | {r1x['disk']['wal_excl_mib']} MiB ({round(r1x['disk']['wal_excl_mib']/c_mib, 3)}×) | {r1t['disk']['wal_excl_mib']} MiB ({round(r1t['disk']['wal_excl_mib']/c_mib, 3)}×) |",
        f"| Total disk (WAL-incl) | {r1x['disk']['total_mib']} MiB [+ state {r1x['disk']['state_mib']} MiB] | {r1t['disk']['total_mib']} MiB |",
        f"| Peak ingest RSS (VmHWM) | {r1x['peak_ingest_rss_mb']} MiB | {r1t['peak_ingest_rss_mb']} MiB |",
        f"| Cold restart time | {r1x['cold_restart_s']} s | {r1t['cold_restart_s']} s |",
        f"| Post-query daemon RSS | {r1x['post_query_rss_mb']} MiB | {r1t['post_query_rss_mb']} MiB |",
        "",
        "## Round 2 — Block-Max WAND Showdown (Cold/Warm Latency & Concurrency QPS)",
        "",
        "| Workload | XERJ p50 / p95 / p99 (ms) & QPS | TreeDB WAL-on p50 / p95 / p99 (ms) & QPS |",
        "| --- | ---: | ---: |",
    ])
    r2x, r2t = rep["round2"]["xerj"], rep["round2"]["treedb"]
    for label, key in [
        ("High-DF Cold (10 q)", "high_df_cold"),
        ("High-DF Warm (10 q)", "high_df_warm"),
        ("Exact Phrase + Slop (5 q)", "phrase_warm"),
    ]:
        xs, ts = r2x[key], r2t[key]
        lines.append(f"| {label} | {xs['p50_ms']} / {xs['p95_ms']} / {xs['p99_ms']} ms | {ts['p50_ms']} / {ts['p95_ms']} / {ts['p99_ms']} ms |")
    for c_key in ("c1", "c8", "c32"):
        xs, ts = r2x["concurrency"][c_key], r2t["concurrency"][c_key]
        lines.append(
            f"| Concurrency `{c_key}` | {xs['p50_ms']} / {xs['p95_ms']} / {xs['p99_ms']} ms (**{xs['qps']} QPS**) | "
            f"{ts['p50_ms']} / {ts['p95_ms']} / {ts['p99_ms']} ms (**{ts['qps']} QPS**) |"
        )

    lines.extend(["", "## Round 3 — Filtered Hybrid Trap (Shared `BAAI/bge-m3`)", ""])
    if rep["round3"].get("skipped"):
        lines.append(f"> **Deferred per GPU budget gate:** {rep['round3'].get('reason', 'skipped')}")
    else:
        r3x, r3t = rep["round3"]["xerj"], rep["round3"]["treedb"]
        lines.extend([
            f"- **Hybrid Ingest:** XERJ `{r3x['ingest_s']} s` ({r3x['embed_texts_delta']:,} embeds, {r3x['disk']['wal_excl_mib']} MiB disk, {r3x['peak_ingest_rss_mb']} MiB peak RSS) vs TreeDB `{r3t['ingest_s']} s` ({r3t['embed_texts_delta']:,} embeds, {r3t['disk']['wal_excl_mib']} MiB disk, {r3t['peak_ingest_rss_mb']} MiB peak RSS).",
            "",
            "| Scope | XERJ Hybrid MRR@10 / R@10 & p50/p95/p99 | TreeDB Hybrid MRR@10 / R@10 & p50/p95/p99 |",
            "| --- | ---: | ---: |",
        ])
        for scope_name in r3t["scopes"]:
            xs, ts = r3x["scopes"][scope_name], r3t["scopes"][scope_name]
            lines.append(
                f"| `{scope_name}` | {xs['overall']['mrr10']} / {xs['overall']['recall10']} ({xs['e2e_latency']['p50_ms']} / {xs['e2e_latency']['p95_ms']} / {xs['e2e_latency']['p99_ms']} ms) | "
                f"{ts['overall']['mrr10']} / {ts['overall']['recall10']} ({ts['e2e_latency']['p50_ms']} / {ts['e2e_latency']['p95_ms']} / {ts['e2e_latency']['p99_ms']} ms) |"
            )

    r4x, r4t = rep["round4"]["xerj"], rep["round4"]["treedb"]
    lines.extend([
        "",
        "## Round 4 — Live Kernel Patch (100 Consecutive Commits)",
        "",
        "| Metric | XERJ (`xerj autoindex` re-run) | TreeDB WAL-on (live `fsnotify`) |",
        "| --- | ---: | ---: |",
        f"| Commits replayed / wall time | {r4x['commits_replayed']} ({r4x['replay_wall_s']} s) | {r4t['commits_replayed']} ({r4t['replay_wall_s']} s) |",
        f"| Freshness SLA p50 / p95 / max | {r4x['freshness_ms']['p50_ms']} / {r4x['freshness_ms']['p95_ms']} / {r4x['freshness_ms']['max_ms']} ms (timeouts={r4x['freshness_timeouts']}) | {r4t['freshness_ms']['p50_ms']} / {r4t['freshness_ms']['p95_ms']} / {r4t['freshness_ms']['max_ms']} ms (timeouts={r4t['freshness_timeouts']}) |",
        f"| Concurrent read p50 / p99 (100ms ticker) | {r4x['concurrent_reads']['p50_ms']} / {r4x['concurrent_reads']['p99_ms']} ms (n={r4x['concurrent_reads']['count']}, err={r4x['concurrent_read_errors']}) | {r4t['concurrent_reads']['p50_ms']} / {r4t['concurrent_reads']['p99_ms']} ms (n={r4t['concurrent_reads']['count']}, err={r4t['concurrent_read_errors']}) |",
        f"| Disk pre -> post-churn -> post-maint (WAL-excl) | {r4x['disk_pre_churn']['wal_excl_mib']} -> {r4x['disk_post_churn_pre_maint']['wal_excl_mib']} -> {r4x['disk_post_maint']['wal_excl_mib']} MiB | {r4t['disk_pre_churn']['wal_excl_mib']} -> {r4t['disk_post_churn_pre_maint']['wal_excl_mib']} -> {r4t['disk_post_maint']['wal_excl_mib']} MiB |",
        "",
        "## Round 5 — Kernel Archaeology Quality",
        "",
        "| Question Set / Category | XERJ MRR@10 / R@5 / R@10 (Ctx B) | TreeDB WAL-on MRR@10 / R@5 / R@10 (Ctx B) |",
        "| --- | ---: | ---: |",
    ])
    for set_name, set_res in rep["round5"].items():
        rx, rt = set_res["xerj"], set_res["treedb"]
        lines.append(
            f"| **{set_name} (overall)** | **{rx['overall']['mrr10']}** / {rx['overall']['recall5']} / {rx['overall']['recall10']} ({int(rx['mean_context_bytes'])} B) | "
            f"**{rt['overall']['mrr10']}** / {rt['overall']['recall5']} / {rt['overall']['recall10']} ({int(rt['mean_context_bytes'])} B) |"
        )
        for cat in sorted(set(rx["by_category"].keys()) | set(rt["by_category"].keys())):
            cx = rx["by_category"].get(cat, {"mrr10": 0, "recall5": 0, "recall10": 0})
            ct = rt["by_category"].get(cat, {"mrr10": 0, "recall5": 0, "recall10": 0})
            lines.append(
                f"| `{set_name}:{cat}` | {cx['mrr10']} / {cx['recall5']} / {cx['recall10']} | {ct['mrr10']} / {ct['recall5']} / {ct['recall10']} |"
            )
    lines.append("")
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--tier", required=True, choices=list(TIERS.keys()))
    ap.add_argument("--linux-repo", required=True, type=Path)
    ap.add_argument("--xerj-bin", required=True, type=Path)
    ap.add_argument("--treedb-bin", required=True, type=Path)
    ap.add_argument("--questions", required=True, type=Path)
    ap.add_argument("--extra-questions", type=Path, default=None)
    ap.add_argument("--embed-url", default="http://127.0.0.1:8089/v1")
    ap.add_argument("--embed-model", default="BAAI/bge-m3")
    ap.add_argument("--work-dir", required=True, type=Path)
    ap.add_argument("--out-dir", required=True, type=Path)
    ap.add_argument("--skip-round3", action="store_true")
    ap.add_argument("--skip-round3-reason", default="GPU budget gate exceeded on full 1.5 GiB Heavyweight tree")
    ap.add_argument("--xerj-max-mem-mb", type=int, default=4096)
    ap.add_argument("--reuse-xerj-hybrid-dir", type=Path, default=None)
    ap.add_argument("--reuse-xerj-hybrid-state", type=Path, default=None)
    ap.add_argument("--reuse-xerj-hybrid-ingest-s", type=float, default=0.0)
    ap.add_argument("--reuse-xerj-hybrid-peak-rss", type=float, default=0.0)
    ap.add_argument("--reuse-xerj-hybrid-embeds", type=int, default=0)
    ap.add_argument("--resume", action="store_true")
    ap.add_argument("--keep-data", action="store_true")
    args = ap.parse_args()

    fs_type = check_not_tmpfs(args.work_dir)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    ckpt_path = args.out_dir / f"checkpoint_{args.tier}.json"
    ckpt: dict[str, Any] = {}
    if args.resume and ckpt_path.exists():
        ckpt = json.loads(ckpt_path.read_text(encoding="utf-8"))
        print(f"[kernel:{args.tier}] loaded checkpoint with keys={sorted(ckpt.keys())}", flush=True)

    def save_ckpt() -> None:
        ckpt_path.write_text(json.dumps(ckpt, indent=2) + "\n", encoding="utf-8")

    questions_main = json.loads(args.questions.read_text(encoding="utf-8"))
    questions_extra = json.loads(args.extra_questions.read_text(encoding="utf-8")) if args.extra_questions else []

    corpus_dir = args.work_dir / f"corpus-{args.tier}"
    print(f"[kernel:{args.tier}] materializing corpus from {args.linux_repo}...", flush=True)
    corpus_meta = materialize_tier_corpus(args.linux_repo, args.tier, corpus_dir)
    print(f"[kernel:{args.tier}] corpus ready: {corpus_meta['files']:,} files, {corpus_meta['mib']} MiB", flush=True)

    base_port = {"featherweight": 19610, "welterweight": 19630, "heavyweight": 19650}[args.tier]
    round1: dict[str, Any] = ckpt.setdefault("round1", {})
    round2: dict[str, Any] = ckpt.setdefault("round2", {})
    round5: dict[str, Any] = ckpt.setdefault("round5", {})

    # === XERJ Lexical (Rounds 1, 2, 5) ===
    print(f"[kernel:{args.tier}] === XERJ Lexical (Rounds 1, 2, 5) ===", flush=True)
    x_data = args.work_dir / f"xerj-lex-{args.tier}-data"
    x_state = args.work_dir / f"xerj-lex-{args.tier}-state"
    for d in (x_data, x_state):
        if d.exists():
            shutil.rmtree(d)
    x_log = args.work_dir / f"xerj-lex-{args.tier}.log"
    x_proc: subprocess.Popen | None = None
    x_mon: PeakRSSMonitor | None = None
    try:
        x_proc, _ = start_xerj_server(args.xerj_bin, x_data, x_state, base_port, x_log, max_mem_mb=args.xerj_max_mem_mb)
        x_mon = PeakRSSMonitor([x_proc.pid])
        x_mon.start()
        x_rc, x_ingest_s, x_out = run_xerj_autoindex(args.xerj_bin, corpus_dir, x_state, base_port, prefix="ax", embed=False)
        _, x_peak_hwm = x_mon.stop()
        x_mon = None
        x_idx_info = xerj_indices_summary(base_port, "ax")
        terminate_proc(x_proc)
        x_proc = None
        x_disk = xerj_disk_breakdown(x_data, x_state)
        # Cold restart
        x_proc, x_restart_s = start_xerj_server(args.xerj_bin, x_data, x_state, base_port, x_log, max_mem_mb=args.xerj_max_mem_mb)

        def x_query_df(q: str) -> float:
            status, _, dt = http_json(
                f"http://127.0.0.1:{base_port}/ax-*/_search?request_cache=false",
                {"query": {"simple_query_string": {"query": q, "fields": ["*"], "lenient": True}}, "size": 10},
            )
            if status != 200:
                raise RuntimeError(f"xerj status={status}")
            return dt

        def x_query_phrase(item: dict[str, Any]) -> float:
            slop_sfx = f"~{item['slop']}" if item["slop"] > 0 else ""
            q_str = f"\"{item['phrase']}\"{slop_sfx}"
            status, parsed, dt = http_json(
                f"http://127.0.0.1:{base_port}/ax-*/_search?request_cache=false&strict_unknown_fields=false",
                {"query": {"simple_query_string": {"query": q_str, "fields": ["*"], "lenient": True}}, "size": 10},
            )
            if status != 200:
                raise RuntimeError(f"xerj phrase status={status} resp={parsed}")
            return dt

        x_r2_cold = summarize_latencies([x_query_df(q) for q in ROUND2_HIGH_DF_QUERIES])
        x_r2_warm = summarize_latencies([x_query_df(q) for q in ROUND2_HIGH_DF_QUERIES])
        x_r2_phrase = summarize_latencies([x_query_phrase(it) for it in ROUND2_PHRASE_QUERIES])
        x_r2_conc = run_concurrency_sweep(x_query_df, ROUND2_HIGH_DF_QUERIES, [1, 8, 32], rounds_per_c=10)

        x_r5_main = eval_questions_xerj(args.xerj_bin, base_port, corpus_dir, x_state, questions_main, mode="lexical", use_def_for_symbols=True)
        x_r5_extra = eval_questions_xerj(args.xerj_bin, base_port, corpus_dir, x_state, questions_extra, mode="lexical", use_def_for_symbols=True) if questions_extra else None

        x_post_rss = round(read_proc_rss_kb(x_proc.pid)[0] / 1024.0, 2)
    finally:
        if x_mon is not None:
            x_mon.stop()
        terminate_proc(x_proc)
        if not args.keep_data:
            shutil.rmtree(x_data, ignore_errors=True)
            shutil.rmtree(x_state, ignore_errors=True)

    round1["xerj"] = {
        "ingest_s": x_ingest_s,
        "autoindex_rc": x_rc,
        "docs_count": x_idx_info["docs_count"],
        "indices": x_idx_info["indices"],
        "disk": x_disk,
        "peak_ingest_rss_mb": x_peak_hwm,
        "cold_restart_s": x_restart_s,
        "post_query_rss_mb": x_post_rss,
    }
    round2["xerj"] = {
        "high_df_cold": x_r2_cold,
        "high_df_warm": x_r2_warm,
        "phrase_warm": x_r2_phrase,
        "concurrency": x_r2_conc,
    }
    print(f"[kernel:{args.tier}] XERJ lexical done: ingest={x_ingest_s}s disk={x_disk['wal_excl_mib']}MiB R2-c1={x_r2_conc['c1']['p50_ms']}ms R5-MRR={x_r5_main['overall']['mrr10']}", flush=True)
    round5.setdefault("featherweight_20", {})["xerj"] = x_r5_main
    if x_r5_extra is not None:
        round5.setdefault("scaleup_extra_10", {})["xerj"] = x_r5_extra
    save_ckpt()

    # === TreeDB WAL-on Lexical (Rounds 1, 2, 5) ===
    print(f"[kernel:{args.tier}] === TreeDB WAL-on Lexical (Rounds 1, 2, 5) ===", flush=True)
    t_data = args.work_dir / f"treedb-lex-{args.tier}-data"
    if t_data.exists():
        shutil.rmtree(t_data)
    t_log = args.work_dir / f"treedb-lex-{args.tier}.log"
    t_proc: subprocess.Popen | None = None
    try:
        t_sync, t_ingest_s, t_peak_hwm = run_treedb_sync(args.treedb_bin, corpus_dir, t_data)
        t_disk = treedb_disk_breakdown(t_data)
        t_proc, t_restart_s = start_treedb_daemon(args.treedb_bin, corpus_dir, t_data, base_port + 1, t_log, watch=False)
        t_mcp = f"http://127.0.0.1:{base_port + 1}/mcp"

        def t_query_df(q: str) -> float:
            _, dt = mcp_call(t_mcp, "search_code", {"query": q, "top_k": 10, "max_chunks_per_file": 1}, req_id=2000)
            return dt

        def t_query_phrase(item: dict[str, Any]) -> float:
            _, dt = mcp_call(t_mcp, "phrase_search", {"phrase": item["phrase"], "slop": item["slop"], "collection": "repo", "top_k": 10, "max_per_parent": 1}, req_id=2100)
            return dt

        t_r2_cold = summarize_latencies([t_query_df(q) for q in ROUND2_HIGH_DF_QUERIES])
        t_r2_warm = summarize_latencies([t_query_df(q) for q in ROUND2_HIGH_DF_QUERIES])
        t_r2_phrase = summarize_latencies([t_query_phrase(it) for it in ROUND2_PHRASE_QUERIES])
        t_r2_conc = run_concurrency_sweep(t_query_df, ROUND2_HIGH_DF_QUERIES, [1, 8, 32], rounds_per_c=10)

        t_r5_main = eval_questions_treedb(t_mcp, questions_main, mode="lexical")
        t_r5_extra = eval_questions_treedb(t_mcp, questions_extra, mode="lexical") if questions_extra else None

        t_post_rss = round(read_proc_rss_kb(t_proc.pid)[0] / 1024.0, 2)
    finally:
        terminate_proc(t_proc)
        if not args.keep_data:
            shutil.rmtree(t_data, ignore_errors=True)

    repo_stats = t_sync.get("repo_sync_log", {}) if isinstance(t_sync, dict) else {}
    round1["treedb"] = {
        "ingest_s": t_ingest_s,
        "files_seen": repo_stats.get("seen", 0),
        "files_indexed": repo_stats.get("indexed", 0),
        "chunks_indexed": repo_stats.get("chunks", 0),
        "files_skipped": repo_stats.get("skipped", 0),
        "disk": t_disk,
        "peak_ingest_rss_mb": t_peak_hwm,
        "cold_restart_s": t_restart_s,
        "post_query_rss_mb": t_post_rss,
    }
    round2["treedb"] = {
        "high_df_cold": t_r2_cold,
        "high_df_warm": t_r2_warm,
        "phrase_warm": t_r2_phrase,
        "concurrency": t_r2_conc,
    }
    round5["featherweight_20"] = {"xerj": x_r5_main, "treedb": t_r5_main}
    if x_r5_extra is not None and t_r5_extra is not None:
        round5["scaleup_extra_10"] = {"xerj": x_r5_extra, "treedb": t_r5_extra}
    print(f"[kernel:{args.tier}] TreeDB lexical done: ingest={t_ingest_s}s disk={t_disk['wal_excl_mib']}MiB R2-c1={t_r2_conc['c1']['p50_ms']}ms R5-MRR={t_r5_main['overall']['mrr10']}", flush=True)
    save_ckpt()

    # === Round 3: Filtered Hybrid Trap ===
    round3: dict[str, Any] = ckpt.get("round3", {})
    if args.skip_round3:
        round3 = {"skipped": True, "reason": args.skip_round3_reason}
        ckpt["round3"] = round3
        save_ckpt()
    elif "xerj" in round3 and "treedb" in round3:
        print(f"[kernel:{args.tier}] reusing checkpointed Round 3", flush=True)
    else:
        print(f"[kernel:{args.tier}] === Round 3: Filtered Hybrid (Shared bge-m3) ===", flush=True)
        scopes: list[tuple[str, dict[str, Any] | None, list[dict[str, Any]]]] = [
            ("unfiltered", None, questions_main),
            ("top_dir=mm", {"top_dir": "mm"}, [q for q in questions_main if any(f.startswith("mm/") for f in q["expected_files"])]),
            ("sub_dir=kernel/sched", {"sub_dir": "kernel/sched"}, [q for q in questions_main if any(f.startswith("kernel/sched/") for f in q["expected_files"])]),
            ("ext=c", {"ext": "c"}, [q for q in questions_main if any(f.endswith(".c") for f in q["expected_files"])]),
        ]
        # XERJ Hybrid
        if "xerj" not in round3:
            reused_xh = args.reuse_xerj_hybrid_dir is not None and args.reuse_xerj_hybrid_dir.exists()
            if reused_xh:
                xh_data = args.reuse_xerj_hybrid_dir
                xh_state = args.reuse_xerj_hybrid_state or (args.work_dir / f"xerj-hyb-{args.tier}-state")
            else:
                xh_data = args.work_dir / f"xerj-hyb-{args.tier}-data"
                xh_state = args.work_dir / f"xerj-hyb-{args.tier}-state"
                for d in (xh_data, xh_state):
                    if d.exists():
                        shutil.rmtree(d)
            xh_log = args.work_dir / f"xerj-hyb-{args.tier}.log"
            emb0 = get_embed_stats(args.embed_url).get("texts_embedded", 0)
            xh_proc: subprocess.Popen | None = None
            xh_mon: PeakRSSMonitor | None = None
            try:
                xh_proc, _ = start_xerj_server(args.xerj_bin, xh_data, xh_state, base_port + 2, xh_log, embed_url=args.embed_url, embed_model=args.embed_model, max_mem_mb=max(args.xerj_max_mem_mb, 6144))
                if reused_xh:
                    xh_rc = 0
                    xh_ingest_s = args.reuse_xerj_hybrid_ingest_s
                    xh_peak_hwm = args.reuse_xerj_hybrid_peak_rss
                    xh_embeds_delta = args.reuse_xerj_hybrid_embeds
                else:
                    xh_mon = PeakRSSMonitor([xh_proc.pid])
                    xh_mon.start()
                    xh_rc, xh_ingest_s, _ = run_xerj_autoindex(args.xerj_bin, corpus_dir, xh_state, base_port + 2, prefix="ax", embed=True)
                    _, xh_peak_hwm = xh_mon.stop()
                    xh_mon = None
                    emb1 = get_embed_stats(args.embed_url).get("texts_embedded", 0)
                    xh_embeds_delta = max(0, emb1 - emb0)
                xh_scopes = {}
                for sname, sfilt, sqs in scopes:
                    if sqs:
                        xh_scopes[sname] = eval_questions_xerj(args.xerj_bin, base_port + 2, corpus_dir, xh_state, sqs, mode="hybrid", scope_filter=sfilt)
                xh_post_rss = round(read_proc_rss_kb(xh_proc.pid)[0] / 1024.0, 2)
                xh_query_peak_hwm = round(read_proc_rss_kb(xh_proc.pid)[1] / 1024.0, 2)
                terminate_proc(xh_proc)
                xh_proc = None
                xh_disk = xerj_disk_breakdown(xh_data, xh_state)
            finally:
                if xh_mon is not None:
                    xh_mon.stop()
                terminate_proc(xh_proc)
                if not args.keep_data and not reused_xh:
                    shutil.rmtree(xh_data, ignore_errors=True)
                    shutil.rmtree(xh_state, ignore_errors=True)
            round3 = {
                "skipped": False,
                "xerj": {
                    "ingest_s": xh_ingest_s,
                    "autoindex_rc": xh_rc,
                    "embed_texts_delta": xh_embeds_delta,
                    "disk": xh_disk,
                    "peak_ingest_rss_mb": xh_peak_hwm,
                    "peak_query_rss_mb": xh_query_peak_hwm,
                    "post_query_rss_mb": xh_post_rss,
                    "scopes": xh_scopes,
                },
            }
            ckpt["round3"] = round3
            save_ckpt()
            print(f"[kernel:{args.tier}] Round 3 XERJ checkpointed (post_rss={xh_post_rss}MiB peak_q_rss={xh_query_peak_hwm}MiB)", flush=True)

        # TreeDB Hybrid
        if "treedb" not in round3:
            th_data = args.work_dir / f"treedb-hyb-{args.tier}-data"
            if th_data.exists():
                shutil.rmtree(th_data)
            th_log = args.work_dir / f"treedb-hyb-{args.tier}.log"
            emb2 = get_embed_stats(args.embed_url).get("texts_embedded", 0)
            th_proc: subprocess.Popen | None = None
            try:
                _, th_ingest_s, th_peak_hwm = run_treedb_sync(args.treedb_bin, corpus_dir, th_data, embed_url=args.embed_url, embed_model=args.embed_model)
                emb3 = get_embed_stats(args.embed_url).get("texts_embedded", 0)
                th_disk = treedb_disk_breakdown(th_data)
                th_proc, _ = start_treedb_daemon(args.treedb_bin, corpus_dir, th_data, base_port + 3, th_log, embed_url=args.embed_url, embed_model=args.embed_model, watch=False)
                th_mcp = f"http://127.0.0.1:{base_port + 3}/mcp"
                th_scopes = {}
                for sname, sfilt, sqs in scopes:
                    if sqs:
                        th_scopes[sname] = eval_questions_treedb(th_mcp, sqs, mode="hybrid", scope_filter=sfilt)
                th_post_rss = round(read_proc_rss_kb(th_proc.pid)[0] / 1024.0, 2)
            finally:
                terminate_proc(th_proc)
                if not args.keep_data:
                    shutil.rmtree(th_data, ignore_errors=True)
            round3["treedb"] = {
                "ingest_s": th_ingest_s,
                "embed_texts_delta": max(0, emb3 - emb2),
                "disk": th_disk,
                "peak_ingest_rss_mb": th_peak_hwm,
                "post_query_rss_mb": th_post_rss,
                "scopes": th_scopes,
            }
            ckpt["round3"] = round3
            save_ckpt()
        print(f"[kernel:{args.tier}] Round 3 done: XERJ={round3['xerj']['ingest_s']}s TreeDB={round3['treedb']['ingest_s']}s", flush=True)

    # === Round 4: Live Kernel Patch (100 Consecutive Commits) ===
    print(f"[kernel:{args.tier}] === Round 4: Live Kernel Patch (100 commits) ===", flush=True)
    commits = extract_100_commits(args.linux_repo, args.tier)
    round4: dict[str, Any] = ckpt.setdefault("round4", {})
    if "treedb" not in round4:
        round4["treedb"] = run_round4_live_patch("treedb", args.linux_repo, corpus_dir, args.tier, commits, args.treedb_bin, args.xerj_bin, args.work_dir, base_port + 4, xerj_max_mem_mb=args.xerj_max_mem_mb)
        save_ckpt()
    if "xerj" not in round4:
        round4["xerj"] = run_round4_live_patch("xerj", args.linux_repo, corpus_dir, args.tier, commits, args.treedb_bin, args.xerj_bin, args.work_dir, base_port + 5, xerj_max_mem_mb=args.xerj_max_mem_mb)
        save_ckpt()
    r4_treedb, r4_xerj = round4["treedb"], round4["xerj"]
    print(f"[kernel:{args.tier}] Round 4 done: TreeDB fresh p50={r4_treedb['freshness_ms']['p50_ms']}ms XERJ fresh p50={r4_xerj['freshness_ms']['p50_ms']}ms", flush=True)

    if not args.keep_data:
        shutil.rmtree(corpus_dir, ignore_errors=True)

    rep = {
        "benchmark": f"linux-kernel-gauntlet-{args.tier}",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "hostname": platform.node(),
            "machine": platform.machine(),
            "cpus": os.cpu_count(),
            "fs_type": fs_type,
        },
        "binaries": {
            "xerj_sha256": sha256_file(args.xerj_bin),
            "treedb_sha256": sha256_file(args.treedb_bin),
        },
        "corpus": corpus_meta,
        "round1": round1,
        "round2": round2,
        "round3": round3,
        "round4": round4,
        "round5": round5,
    }
    (args.out_dir / f"results_{args.tier}.json").write_text(json.dumps(rep, indent=2) + "\n", encoding="utf-8")
    md = format_markdown(rep)
    (args.out_dir / f"report_{args.tier}.md").write_text(md + "\n", encoding="utf-8")
    print("\n" + md, flush=True)


if __name__ == "__main__":
    main()
