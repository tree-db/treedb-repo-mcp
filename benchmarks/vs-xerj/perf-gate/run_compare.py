#!/usr/bin/env python3
"""Head-to-head benchmark runner for Bench Node 2 (#31 — Away Game Pt 2):
XERJ v1.0.0-rc.105 Perf-Gate (`gen_corpus.py --size-mb 200 --seed 2421`) &
Idle-Budget (`/proc` CPU %, voluntary+nonvoluntary wakeups/s, steady RSS).

Runs two clearly labeled slices on real NVMe disk (one engine at a time):
  1. `code_md_parity`: exact same `.rs/.go/.py/.ts/.md` subset (~100.4 MiB, ~6,107 files)
     for strict file-for-file parity between XERJ and WAL-on treedb-repo-mcp.
  2. `full_smoke_200mb`: entire XERJ 200 MiB smoke corpus (8,772 files incl. CSV/JSONL/
     logs/HTML/JSON) comparing XERJ default autoindex (at the `smoke` 2048 MiB cap,
     plus a labeled 3072 MiB fallback arm if the 2048 MiB breaker trips on high-core
     hosts) vs WAL-on treedb-repo-mcp default (intentionally skipping numeric/log dumps)
     AND treedb-repo-mcp with `--include-ext`.

Also measures the 120s idle budget (after 5s drain) on the code_md_parity store for:
  - XERJ default idle daemon
  - treedb-repo-mcp `--no-github --git-poll 0 --maintain-interval 0 --skip-initial-sync --no-watch` (pure idle)
  - treedb-repo-mcp `--no-github --git-poll 0 --maintain-interval 0 --skip-initial-sync` (live fsnotify watcher active)

Requires Python 3.10+ (stdlib only).
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import re
import shutil
import statistics
import subprocess
import threading
import time
import urllib.request
from pathlib import Path
from typing import Any

BREAKER_RE = re.compile(r"engaging the parent memory circuit breaker", re.I)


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


def read_proc_status(pid: int) -> dict[str, int]:
    out = {"vm_rss_kb": 0, "vm_hwm_kb": 0, "rss_anon_kb": 0, "voluntary_ctxt": 0, "nonvoluntary_ctxt": 0}
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    out["vm_rss_kb"] = int(line.split()[1])
                elif line.startswith("VmHWM:"):
                    out["vm_hwm_kb"] = int(line.split()[1])
                elif line.startswith("RssAnon:"):
                    out["rss_anon_kb"] = int(line.split()[1])
                elif line.startswith("voluntary_ctxt_switches:"):
                    out["voluntary_ctxt"] = int(line.split()[1])
                elif line.startswith("nonvoluntary_ctxt_switches:"):
                    out["nonvoluntary_ctxt"] = int(line.split()[1])
    except OSError:
        pass
    return out


def read_proc_cpu_ticks(pid: int) -> int:
    """Return utime + stime clock ticks across the process (all threads)."""
    try:
        raw = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8", errors="replace")
        rparen = raw.rfind(")")
        fields = raw[rparen + 2:].split()
        # fields[11] = utime, fields[12] = stime (0-based after comm)
        return int(fields[11]) + int(fields[12])
    except Exception:
        return 0


def read_proc_tree_wakeups(pid: int) -> int:
    """Sum voluntary + nonvoluntary context switches across all threads in /proc/<pid>/task."""
    total = 0
    task_dir = Path(f"/proc/{pid}/task")
    if not task_dir.exists():
        st = read_proc_status(pid)
        return st["voluntary_ctxt"] + st["nonvoluntary_ctxt"]
    for tid_dir in task_dir.iterdir():
        try:
            with (tid_dir / "status").open("r", encoding="utf-8", errors="replace") as f:
                for line in f:
                    if line.startswith("voluntary_ctxt_switches:") or line.startswith("nonvoluntary_ctxt_switches:"):
                        total += int(line.split()[1])
        except OSError:
            pass
    return total


def measure_idle_window(proc: subprocess.Popen, drain_s: float = 5.0, window_s: float = 120.0) -> dict[str, Any]:
    if proc.poll() is not None:
        raise RuntimeError(f"daemon exited before idle drain (rc={proc.returncode})")
    time.sleep(drain_s)
    if proc.poll() is not None:
        raise RuntimeError(f"daemon exited during idle drain (rc={proc.returncode})")
    pid = proc.pid
    clk_tck = os.sysconf(os.sysconf_names["SC_CLK_TCK"])
    t0 = time.monotonic()
    cpu0 = read_proc_cpu_ticks(pid)
    wk0 = read_proc_tree_wakeups(pid)
    time.sleep(window_s)
    if proc.poll() is not None:
        raise RuntimeError(f"daemon exited during idle window (rc={proc.returncode})")
    t1 = time.monotonic()
    cpu1 = read_proc_cpu_ticks(pid)
    wk1 = read_proc_tree_wakeups(pid)
    st = read_proc_status(pid)
    dt = max(t1 - t0, 1e-6)
    cpu_sec = max(0.0, (cpu1 - cpu0) / float(clk_tck))
    cpu_pct = (cpu_sec / dt) * 100.0
    wakeups_per_s = max(0.0, (wk1 - wk0) / dt)
    return {
        "drain_s": drain_s,
        "window_s": round(dt, 2),
        "cpu_ms": round(cpu_sec * 1000.0, 2),
        "cpu_pct_of_one_core": round(cpu_pct, 4),
        "wakeups_total": max(0, wk1 - wk0),
        "wakeups_per_s": round(wakeups_per_s, 2),
        "end_rss_mb": round(st["vm_rss_kb"] / 1024.0, 2),
        "end_rss_anon_mb": round(st["rss_anon_kb"] / 1024.0, 2),
        "end_hwm_mb": round(st["vm_hwm_kb"] / 1024.0, 2),
    }


class PeakRSSMonitor:
    def __init__(self, pids: list[int], interval_s: float = 0.2) -> None:
        self._pids = list(pids)
        self._interval = interval_s
        self._stop = threading.Event()
        self.peak_by_pid: dict[int, int] = {}
        self.peak_total_rss_kb = 0
        self._thread = threading.Thread(target=self._run, daemon=True)

    def add_pid(self, pid: int) -> None:
        self._pids.append(pid)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> tuple[float, dict[int, float]]:
        self._stop.set()
        self._thread.join(timeout=2.0)
        return (
            round(self.peak_total_rss_kb / 1024.0, 2),
            {pid: round(kb / 1024.0, 2) for pid, kb in self.peak_by_pid.items()},
        )

    def _run(self) -> None:
        while not self._stop.is_set():
            tot = 0
            for pid in list(self._pids):
                st = read_proc_status(pid)
                r = st["vm_rss_kb"]
                h = max(r, st["vm_hwm_kb"])
                tot += r
                if h > self.peak_by_pid.get(pid, 0):
                    self.peak_by_pid[pid] = h
            if tot > self.peak_total_rss_kb:
                self.peak_total_rss_kb = tot
            self._stop.wait(self._interval)


def percentile(values: list[float], p: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    idx = min(len(xs) - 1, max(0, int(round((p / 100.0) * (len(xs) - 1)))))
    return round(xs[idx], 3)


def summarize_latencies(ms_list: list[float]) -> dict[str, Any]:
    if not ms_list:
        return {"count": 0, "p50_ms": 0.0, "p95_ms": 0.0, "p99_ms": 0.0, "max_ms": 0.0, "mean_ms": 0.0}
    return {
        "count": len(ms_list),
        "p50_ms": percentile(ms_list, 50),
        "p95_ms": percentile(ms_list, 95),
        "p99_ms": percentile(ms_list, 99),
        "max_ms": round(max(ms_list), 3),
        "mean_ms": round(statistics.fmean(ms_list), 3),
    }


def wait_http_ok(url: str, timeout_s: float = 120.0) -> float:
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
        proc.wait(timeout=30)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=10)


class MCPHTTPClient:
    def __init__(self, url: str) -> None:
        self.url = url
        self._id = 0
        self._session_id: str | None = None
        self._init()

    def _post(self, body: dict[str, Any]) -> dict[str, Any]:
        data = json.dumps(body).encode("utf-8")
        headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        if self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        req = urllib.request.Request(self.url, data=data, headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=60.0) as resp:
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
                "clientInfo": {"name": "vs-xerj-perf-gate", "version": "1.0"},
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


def build_code_md_parity_corpus(src_corpus: Path, dst_corpus: Path) -> tuple[int, int]:
    """Create a hardlinked tree containing only .rs, .go, .py, .ts, .md files."""
    if dst_corpus.exists():
        shutil.rmtree(dst_corpus)
    keep_exts = {".rs", ".go", ".py", ".ts", ".md"}
    files = 0
    total_bytes = 0
    for p in src_corpus.rglob("*"):
        if not p.is_file() or p.suffix.lower() not in keep_exts:
            continue
        rel = p.relative_to(src_corpus)
        target = dst_corpus / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        os.link(p, target)
        files += 1
        total_bytes += p.stat().st_size
    return files, total_bytes


def run_xerj_slice(
    xerj_bin: Path,
    corpus_dir: Path,
    queries: list[str],
    work_dir: Path,
    slice_name: str,
    port: int,
    corpus_bytes: int,
    measure_idle: bool,
    idle_window_s: float,
    mem_cap_mb: int = 2048,
) -> dict[str, Any]:
    data_dir = work_dir / f"data-xerj-{slice_name}"
    home_dir = work_dir / f"home-xerj-{slice_name}"
    state_dir = work_dir / f"state-xerj-{slice_name}"
    shutil.rmtree(data_dir, ignore_errors=True)
    shutil.rmtree(home_dir, ignore_errors=True)
    shutil.rmtree(state_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)
    home_dir.mkdir(parents=True)
    state_dir.mkdir(parents=True)

    url = f"http://127.0.0.1:{port}"
    env = dict(
        os.environ,
        HOME=str(home_dir),
        XERJ_DISABLE_FEEDBACK="true",
        XERJ_MAX_PROCESS_MEMORY_MB=str(mem_cap_mb),
    )
    env.pop("XERJ_API_KEY", None)

    ver = subprocess.check_output([str(xerj_bin), "--version"], text=True).strip()
    srv_log = work_dir / f"xerj-{slice_name}.log"
    if srv_log.exists():
        srv_log.unlink()

    def start_server() -> tuple[subprocess.Popen, float, Any]:
        lf = srv_log.open("ab")
        proc = None
        try:
            proc = subprocess.Popen(
                [str(xerj_bin), "--insecure", "--data-dir", str(data_dir), "--port", str(port), "--disable-feedback"],
                env=env,
                stdout=lf,
                stderr=lf,
            )
            boot_s = wait_http_ok(f"{url}/_cluster/health", timeout_s=120.0)
            return proc, boot_s, lf
        except Exception:
            if proc is not None:
                terminate_proc(proc)
            lf.close()
            raise

    srv, _, srv_lf = start_server()
    try:
        node_pid = srv.pid
        mon = PeakRSSMonitor([node_pid])
        mon.start()
        t0 = time.perf_counter()
        idx_proc = subprocess.Popen(
            [
                str(xerj_bin), "autoindex", str(corpus_dir),
                "--url", url,
                "--prefix", "pg",
                "--state-dir", str(state_dir),
                "--approve", "proceed",
                "--json",
                "--progress", "plain",
                "--disable-feedback",
            ],
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        client_pid = idx_proc.pid
        mon.add_pid(client_pid)
        idx_out, idx_err = idx_proc.communicate()
        ingest_s = round(time.perf_counter() - t0, 3)
        _, peaks = mon.stop()

        # Flush + graceful stop for clean disk measurement & cold restart
        try:
            req = urllib.request.Request(f"{url}/_flush", method="POST", data=b"")
            with urllib.request.urlopen(req, timeout=60.0):
                pass
        except Exception:
            pass
        terminate_proc(srv)
        srv_lf.close()

        log_txt = srv_log.read_text(encoding="utf-8", errors="replace") if srv_log.exists() else ""
        breaker_trips = len(BREAKER_RE.findall(log_txt))

        autoindex_summary: dict[str, Any] = {}
        try:
            s_out = idx_out.strip()
            if "{" in s_out:
                j = json.loads(s_out[s_out.index("{"):])
                for k in ("files_total", "files_indexed", "records_total", "docs_per_sec", "workers", "bulk_congestion_events", "files_junk"):
                    if k in j:
                        autoindex_summary[k] = j[k]
        except Exception:
            pass

        wal_incl = du_bytes(data_dir)
        wal_excl = du_bytes(
            data_dir,
            exclude_fn=lambda p, is_dir: (not is_dir and p.name.endswith(".wal")) or (is_dir and p.name == "wal"),
        )
        state_bytes = du_bytes(state_dir) + du_bytes(home_dir)

        ingest_ok = idx_proc.returncode in (0, 3)
        if not ingest_ok:
            return {
                "engine": "xerj",
                "slice": slice_name,
                "version": ver,
                "binary_sha256": sha256_file(xerj_bin),
                "mem_cap_mb": mem_cap_mb,
                "ingest_ok": False,
                "ingest_rc": idx_proc.returncode,
                "ingest_s": ingest_s,
                "ingest_mib_s": round((corpus_bytes / (1024 * 1024)) / ingest_s, 2) if ingest_s > 0 else 0.0,
                "breaker_trips": breaker_trips,
                "autoindex_summary": autoindex_summary,
                "error_tail": (idx_err[-600:] or idx_out[-600:]).strip(),
                "disk_wal_excl_bytes": wal_excl,
                "disk_wal_incl_bytes": wal_incl,
                "state_dir_bytes": state_bytes,
                "disk_plus_state_bytes": wal_incl + state_bytes,
                "disk_ratio_wal_excl": round(wal_excl / corpus_bytes, 3),
                "disk_ratio_wal_incl": round(wal_incl / corpus_bytes, 3),
                "disk_plus_state_ratio": round((wal_incl + state_bytes) / corpus_bytes, 3),
                "peak_node_rss_mb": peaks.get(node_pid, 0.0),
                "peak_client_rss_mb": peaks.get(client_pid, 0.0),
            }

        srv, cold_restart_s, srv_lf = start_server()

        num_indices = 0
        indexed_docs = 0
        try:
            with urllib.request.urlopen(f"{url}/_cat/indices/pg-*?format=json", timeout=10.0) as resp:
                cats = json.loads(resp.read().decode("utf-8"))
                num_indices = len(cats)
                indexed_docs = sum(int(c.get("docs.count", 0)) for c in cats)
        except Exception:
            pass

        idle_stats = measure_idle_window(srv, drain_s=5.0, window_s=idle_window_s) if measure_idle else None

        # 60 uncached queries matching XERJ gate.py (simple_query_string + CLI xerj search)
        raw_ms_list = []
        raw_took_list = []
        raw_hits = 0
        raw_errors = 0
        cli_ms_list = []
        cli_took_list = []
        cli_hits = 0
        cli_errors = 0

        for q in queries:
            body = json.dumps({
                "size": 10,
                "query": {"simple_query_string": {"query": q, "fields": ["*"], "lenient": True}},
            }).encode("utf-8")
            req = urllib.request.Request(
                f"{url}/pg-*/_search?request_cache=false",
                data=body,
                headers={"Content-Type": "application/json"},
                method="POST",
            )
            qt0 = time.perf_counter()
            try:
                with urllib.request.urlopen(req, timeout=30.0) as resp:
                    payload = json.loads(resp.read().decode("utf-8"))
                raw_ms_list.append((time.perf_counter() - qt0) * 1000.0)
                if isinstance(payload.get("took"), (int, float)):
                    raw_took_list.append(float(payload["took"]))
                if payload.get("hits", {}).get("hits"):
                    raw_hits += 1
            except Exception:
                raw_errors += 1
                raw_ms_list.append((time.perf_counter() - qt0) * 1000.0)

        post_raw_st = read_proc_status(srv.pid)

        for q in queries:
            qt0 = time.perf_counter()
            r = subprocess.run(
                [str(xerj_bin), "search", "--url", url, "--prefix", "pg", "--json", "-k", "10", q],
                env=env,
                capture_output=True,
                text=True,
            )
            cli_ms_list.append((time.perf_counter() - qt0) * 1000.0)
            if r.returncode == 0:
                try:
                    payload = json.loads(r.stdout)
                    if isinstance(payload.get("took"), (int, float)):
                        cli_took_list.append(float(payload["took"]))
                    if payload.get("hits", {}).get("hits"):
                        cli_hits += 1
                except Exception:
                    cli_errors += 1
            else:
                cli_errors += 1

        post_cli_st = read_proc_status(srv.pid)
        denom_bytes = max(corpus_bytes, 1)
        denom_q = max(len(queries), 1)
        return {
            "engine": "xerj",
            "slice": slice_name,
            "version": ver,
            "binary_sha256": sha256_file(xerj_bin),
            "mem_cap_mb": mem_cap_mb,
            "ingest_ok": True,
            "ingest_s": ingest_s,
            "ingest_mib_s": round((corpus_bytes / (1024 * 1024)) / ingest_s, 2) if ingest_s > 0 else 0.0,
            "ingest_rc": idx_proc.returncode,
            "breaker_trips": breaker_trips,
            "autoindex_summary": autoindex_summary,
            "num_indices": num_indices,
            "indexed_docs": indexed_docs,
            "disk_wal_excl_bytes": wal_excl,
            "disk_wal_incl_bytes": wal_incl,
            "state_dir_bytes": state_bytes,
            "disk_plus_state_bytes": wal_incl + state_bytes,
            "disk_ratio_wal_excl": round(wal_excl / denom_bytes, 3),
            "disk_ratio_wal_incl": round(wal_incl / denom_bytes, 3),
            "disk_plus_state_ratio": round((wal_incl + state_bytes) / denom_bytes, 3),
            "peak_node_rss_mb": peaks.get(node_pid, 0.0),
            "peak_client_rss_mb": peaks.get(client_pid, 0.0),
            "cold_restart_s": cold_restart_s,
            "idle_budget": idle_stats,
            "queries_count": len(queries),
            "raw_http_hits_pct": round(100.0 * raw_hits / denom_q, 1),
            "raw_http_errors": raw_errors,
            "raw_http_latency": summarize_latencies(raw_ms_list),
            "raw_http_server_took": summarize_latencies(raw_took_list),
            "cli_hits_pct": round(100.0 * cli_hits / denom_q, 1),
            "cli_errors": cli_errors,
            "cli_latency": summarize_latencies(cli_ms_list),
            "cli_server_took": summarize_latencies(cli_took_list),
            "post_query_rss_mb": round(post_raw_st["vm_rss_kb"] / 1024.0, 2),
            "post_cli_query_rss_mb": round(post_cli_st["vm_rss_kb"] / 1024.0, 2),
        }
    finally:
        terminate_proc(srv)
        if not srv_lf.closed:
            srv_lf.close()


def run_treedb_slice(
    treedb_bin: Path,
    corpus_dir: Path,
    queries: list[str],
    work_dir: Path,
    slice_name: str,
    port: int,
    corpus_bytes: int,
    extra_flags: list[str],
    measure_idle: bool,
    idle_window_s: float,
) -> dict[str, Any]:
    data_dir = work_dir / f"data-treedb-{slice_name}"
    shutil.rmtree(data_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)

    ver = subprocess.check_output([str(treedb_bin), "version"], text=True).strip()

    sync_cmd = [
        str(treedb_bin), "sync",
        "--repo", str(corpus_dir),
        "--data-dir", str(data_dir),
        "--no-github",
        "--durability-profile", "command_wal_durable",
        *extra_flags,
    ]
    t0 = time.perf_counter()
    sync_proc = subprocess.Popen(sync_cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    mon = PeakRSSMonitor([sync_proc.pid])
    mon.start()
    sync_out, sync_err = sync_proc.communicate()
    ingest_s = round(time.perf_counter() - t0, 3)
    _, peaks = mon.stop()
    if sync_proc.returncode != 0:
        raise RuntimeError(f"treedb sync ({slice_name}) failed rc={sync_proc.returncode}: {sync_out[-400:]}\n{sync_err[-400:]}")

    treedb_dir = data_dir / "treedb"
    wal_incl = du_bytes(treedb_dir)
    wal_excl = du_bytes(
        treedb_dir,
        exclude_fn=lambda p, is_dir: (
            (is_dir and (p.name == "wal" or p.name.startswith("command_wal")))
            or (not is_dir and (p.name.endswith(".wal") or p.name.startswith("command_wal")))
        ),
    )

    def start_daemon(no_watch: bool, p: int) -> tuple[subprocess.Popen, float, Any]:
        http_addr = f"127.0.0.1:{p}"
        srv_log = work_dir / f"treedb-{slice_name}-watch{not no_watch}.log"
        lf = srv_log.open("wb")
        proc = None
        try:
            cmd = [
                str(treedb_bin), "daemon",
                "--repo", str(corpus_dir),
                "--data-dir", str(data_dir),
                "--http", http_addr,
                "--no-github",
                "--git-poll", "0",
                "--maintain-interval", "0",
                "--skip-initial-sync",
                "--durability-profile", "command_wal_durable",
                *extra_flags,
            ]
            if no_watch:
                cmd.append("--no-watch")
            proc = subprocess.Popen(cmd, stdout=lf, stderr=lf)
            boot_s = wait_http_ok(f"http://{http_addr}/health", timeout_s=120.0)
            return proc, boot_s, lf
        except Exception:
            if proc is not None:
                terminate_proc(proc)
            lf.close()
            raise

    daemon, cold_restart_s, lf = start_daemon(no_watch=True, p=port)
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/status", timeout=10.0) as resp:
            status_obj = json.loads(resp.read().decode("utf-8"))

        idle_no_watch = measure_idle_window(daemon, drain_s=5.0, window_s=idle_window_s) if measure_idle else None

        client = MCPHTTPClient(f"http://127.0.0.1:{port}/mcp")
        http_ms_list = []
        srv_ms_list = []
        hits_count = 0
        mcp_errors = 0
        for q in queries:
            qt0 = time.perf_counter()
            try:
                res = client.call_tool("search_code", {"query": q, "top_k": 10})
                http_ms_list.append((time.perf_counter() - qt0) * 1000.0)
                if isinstance(res.get("elapsed_ms"), (int, float)):
                    srv_ms_list.append(float(res["elapsed_ms"]))
                if res.get("hits"):
                    hits_count += 1
            except Exception:
                mcp_errors += 1
                http_ms_list.append((time.perf_counter() - qt0) * 1000.0)

        post_st = read_proc_status(daemon.pid)
    finally:
        terminate_proc(daemon)
        lf.close()

    idle_watch = None
    if measure_idle:
        d_watch, watch_boot_s, lf_w = start_daemon(no_watch=False, p=port + 1)
        try:
            idle_watch = measure_idle_window(d_watch, drain_s=5.0, window_s=idle_window_s)
            idle_watch["boot_s"] = watch_boot_s
        finally:
            terminate_proc(d_watch)
            lf_w.close()

    repo_state = status_obj.get("repo_sync_state") or {}
    denom_bytes = max(corpus_bytes, 1)
    denom_q = max(len(queries), 1)
    return {
        "engine": f"treedb-repo-mcp ({slice_name})",
        "slice": slice_name,
        "version": ver,
        "binary_sha256": sha256_file(treedb_bin),
        "extra_flags": extra_flags,
        "ingest_s": ingest_s,
        "ingest_mib_s": round((corpus_bytes / (1024 * 1024)) / ingest_s, 2) if ingest_s > 0 else 0.0,
        "files_indexed": repo_state.get("files_indexed"),
        "chunks_indexed": repo_state.get("chunks_indexed"),
        "files_skipped": repo_state.get("files_skipped", 0),
        "disk_wal_excl_bytes": wal_excl,
        "disk_wal_incl_bytes": wal_incl,
        "disk_ratio_wal_excl": round(wal_excl / denom_bytes, 3),
        "disk_ratio_wal_incl": round(wal_incl / denom_bytes, 3),
        "peak_ingest_rss_mb": peaks.get(sync_proc.pid, 0.0),
        "cold_restart_s": cold_restart_s,
        "idle_budget_no_watch": idle_no_watch,
        "idle_budget_watch": idle_watch,
        "queries_count": len(queries),
        "mcp_hits_pct": round(100.0 * hits_count / denom_q, 1),
        "mcp_errors": mcp_errors,
        "mcp_http_latency": summarize_latencies(http_ms_list),
        "mcp_server_elapsed": summarize_latencies(srv_ms_list),
        "post_query_rss_mb": round(post_st["vm_rss_kb"] / 1024.0, 2),
        "status_collections": status_obj.get("collections", []),
    }


def format_markdown(rep: dict[str, Any]) -> str:
    s1x = rep["slice1_code_md"]["xerj"]
    s1t = rep["slice1_code_md"]["treedb"]
    s2 = rep["slice2_full_200mb"]
    s2x_2048 = s2["xerj_2048mb"]
    s2x = s2.get("xerj_3072mb") or s2x_2048
    s2td = s2["treedb_default"]
    s2ti = s2["treedb_include_all"]

    def mib(b: int) -> str:
        return f"{b / (1024*1024):.2f} MiB"

    xerj_s2_label = f"XERJ `v1.0.0-rc.105` ({s2x['mem_cap_mb']} MiB cap)"
    lines = [
        "# Bench Node 2 (#31): Away Game Pt 2 — XERJ Perf-Gate (`smoke` 200 MiB) & Idle-Budget",
        "",
        f"- **Host:** `{rep['host']['hostname']}` ({rep['host']['machine']}, {rep['host']['cpus']} CPUs, filesystem `{rep['host']['fs_type']}`)",
        f"- **Generator:** XERJ `v1.0.0-rc.105` `scripts/perf/gen_corpus.py --size-mb 200 --seed 2421` (`{rep['corpus_full']['files']}` files, `{mib(rep['corpus_full']['bytes'])}`, `60` distinct uncached planted queries)",
        f"- **XERJ:** `{s1x['version']}` (default lexical; `XERJ_MAX_PROCESS_MEMORY_MB=2048` per `budgets.toml` `[tier.smoke]`, plus labeled `3072 MiB` retry if the `2048 MiB` breaker trips)",
        f"- **TreeDB:** `treedb-repo-mcp` (`--durability-profile command_wal_durable`, WAL-on, `ValueLogGenerationOff`)",
        "",
        "## Slice 1 — Strict Code + Markdown Parity (`" + str(rep["corpus_code_md"]["files"]) + "` `.rs/.go/.py/.ts/.md` files, " + mib(rep["corpus_code_md"]["bytes"]) + ")",
        "",
        "| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (`command_wal_durable`) |",
        "| --- | ---: | ---: |",
        f"| Cold ingest wall time | {s1x['ingest_s']} s ({s1x['ingest_mib_s']} MiB/s) | {s1t['ingest_s']} s ({s1t['ingest_mib_s']} MiB/s) |",
        f"| Indexed / skipped | {s1x['indexed_docs']} docs ({s1x['num_indices']} indices, rc={s1x['ingest_rc']}, breaker={s1x['breaker_trips']}) | {s1t['files_indexed']} files / {s1t['chunks_indexed']} chunks ({s1t['files_skipped']} skipped) |",
        f"| Durable disk (WAL-excl) | {mib(s1x['disk_wal_excl_bytes'])} ({s1x['disk_ratio_wal_excl']}×) | {mib(s1t['disk_wal_excl_bytes'])} ({s1t['disk_ratio_wal_excl']}×) |",
        f"| Total disk (WAL-incl) | {mib(s1x['disk_wal_incl_bytes'])} ({s1x['disk_ratio_wal_incl']}×) [+ state {mib(s1x['state_dir_bytes'])}] | {mib(s1t['disk_wal_incl_bytes'])} ({s1t['disk_ratio_wal_incl']}×) |",
        f"| Peak ingest RSS (node / client) | {s1x['peak_node_rss_mb']} MiB / {s1x['peak_client_rss_mb']} MiB | {s1t['peak_ingest_rss_mb']} MiB (single process) |",
        f"| Cold restart time | {s1x['cold_restart_s']} s | {s1t['cold_restart_s']} s |",
        f"| 60 uncached queries hit rate | {s1x['raw_http_hits_pct']}% (raw) / {s1x['cli_hits_pct']}% (CLI) | {s1t['mcp_hits_pct']}% (MCP) |",
        f"| 60 uncached server p50 / p95 / p99 / max | {s1x['raw_http_server_took']['p50_ms']} / {s1x['raw_http_server_took']['p95_ms']} / {s1x['raw_http_server_took']['p99_ms']} / {s1x['raw_http_server_took']['max_ms']} ms (raw) | {s1t['mcp_server_elapsed']['p50_ms']} / {s1t['mcp_server_elapsed']['p95_ms']} / {s1t['mcp_server_elapsed']['p99_ms']} / {s1t['mcp_server_elapsed']['max_ms']} ms |",
        f"| 60 uncached end-to-end p50 / p95 / p99 / max | {s1x['raw_http_latency']['p50_ms']} / {s1x['raw_http_latency']['p95_ms']} / {s1x['raw_http_latency']['p99_ms']} / {s1x['raw_http_latency']['max_ms']} ms (raw HTTP) | {s1t['mcp_http_latency']['p50_ms']} / {s1t['mcp_http_latency']['p95_ms']} / {s1t['mcp_http_latency']['p99_ms']} / {s1t['mcp_http_latency']['max_ms']} ms (HTTP MCP) |",
        f"| Post-query daemon RSS | {s1x['post_query_rss_mb']} MiB | {s1t['post_query_rss_mb']} MiB |",
        "",
        "### 120s Idle Budget (Measured on Slice 1 after 5s boot drain)",
        "",
        "| Daemon Mode | CPU (% of 1 core) | CPU total (ms) | Wakeups/s | End RSS | End RssAnon |",
        "| --- | ---: | ---: | ---: | ---: | ---: |",
    ]
    ix = s1x["idle_budget"]
    it_nw = s1t["idle_budget_no_watch"]
    it_w = s1t["idle_budget_watch"]
    lines.extend([
        f"| XERJ default idle daemon (gate: <0.5% CPU, <100/s) | {ix['cpu_pct_of_one_core']}% | {ix['cpu_ms']} ms | {ix['wakeups_per_s']}/s | {ix['end_rss_mb']} MiB | {ix['end_rss_anon_mb']} MiB |",
        f"| TreeDB daemon (`--no-github --git-poll 0 --maintain-interval 0 --skip-initial-sync --no-watch`) | {it_nw['cpu_pct_of_one_core']}% | {it_nw['cpu_ms']} ms | {it_nw['wakeups_per_s']}/s | {it_nw['end_rss_mb']} MiB | {it_nw['end_rss_anon_mb']} MiB |",
        f"| TreeDB daemon (`--no-github --git-poll 0 --maintain-interval 0 --skip-initial-sync`, `fsnotify` active) | {it_w['cpu_pct_of_one_core']}% | {it_w['cpu_ms']} ms | {it_w['wakeups_per_s']}/s | {it_w['end_rss_mb']} MiB | {it_w['end_rss_anon_mb']} MiB |",
        "",
        "## Slice 2 — Full 200 MiB `smoke` Corpus (`" + str(rep["corpus_full"]["files"]) + "` files, incl. CSV/JSONL/logs/HTML/JSON)",
        "",
    ])
    if not s2x_2048.get("ingest_ok"):
        lines.extend([
            f"> **XERJ `[tier.smoke]` (`XERJ_MAX_PROCESS_MEMORY_MB=2048`) gate failure:** `xerj autoindex` exited `rc={s2x_2048['ingest_rc']}` after `{s2x_2048['ingest_s']} s` (peak node RSS `{s2x_2048['peak_node_rss_mb']} MiB`, parent memory circuit breaker tripped `{s2x_2048['breaker_trips']}` times; `budgets.toml` requires `max_breaker_trips = 0`). To still report full Slice 2 query/disk numbers for XERJ, the table below shows the labeled `3072 MiB` retry arm (`XERJ_MAX_PROCESS_MEMORY_MB=3072`, matching XERJ's `1gb`/`5gb` budget cap).",
            "",
        ])

    if s2x.get("ingest_ok"):
        lines.extend([
            f"| Metric | {xerj_s2_label} | TreeDB WAL-on (default exclusions) | TreeDB WAL-on (`--include-ext json,jsonl,csv,log,yaml,html --max-file-bytes 16 MiB`) |",
            "| --- | ---: | ---: | ---: |",
            f"| Cold ingest wall time (gate: ≥1.5 MB/s) | {s2x['ingest_s']} s ({s2x['ingest_mib_s']} MiB/s) | {s2td['ingest_s']} s ({s2td['ingest_mib_s']} MiB/s) | {s2ti['ingest_s']} s ({s2ti['ingest_mib_s']} MiB/s) |",
            f"| Indexed / skipped | {s2x['indexed_docs']} docs ({s2x['num_indices']} indices, rc={s2x['ingest_rc']}, breaker={s2x['breaker_trips']}) | {s2td['files_indexed']} files / {s2td['chunks_indexed']} chunks ({s2td['files_skipped']} skipped) | {s2ti['files_indexed']} files / {s2ti['chunks_indexed']} chunks ({s2ti['files_skipped']} skipped) |",
            f"| Durable disk (WAL-excl) | {mib(s2x['disk_wal_excl_bytes'])} ({s2x['disk_ratio_wal_excl']}×) | {mib(s2td['disk_wal_excl_bytes'])} ({s2td['disk_ratio_wal_excl']}×) | {mib(s2ti['disk_wal_excl_bytes'])} ({s2ti['disk_ratio_wal_excl']}×) |",
            f"| Total disk (WAL-incl) | {mib(s2x['disk_wal_incl_bytes'])} ({s2x['disk_ratio_wal_incl']}×) [+ state {mib(s2x['state_dir_bytes'])}] | {mib(s2td['disk_wal_incl_bytes'])} ({s2td['disk_ratio_wal_incl']}×) | {mib(s2ti['disk_wal_incl_bytes'])} ({s2ti['disk_ratio_wal_incl']}×) |",
            f"| Peak ingest RSS (node / client) | {s2x['peak_node_rss_mb']} MiB / {s2x['peak_client_rss_mb']} MiB | {s2td['peak_ingest_rss_mb']} MiB | {s2ti['peak_ingest_rss_mb']} MiB |",
            f"| Cold restart (gate: ≤60 s) | {s2x['cold_restart_s']} s | {s2td['cold_restart_s']} s | {s2ti['cold_restart_s']} s |",
            f"| 60 uncached hit rate (gate: ≥90%) | {s2x['raw_http_hits_pct']}% (raw) / {s2x['cli_hits_pct']}% (CLI) | {s2td['mcp_hits_pct']}% | {s2ti['mcp_hits_pct']}% |",
            f"| 60 uncached server p50 / p95 / max | {s2x['raw_http_server_took']['p50_ms']} / {s2x['raw_http_server_took']['p95_ms']} / {s2x['raw_http_server_took']['max_ms']} ms (raw) | {s2td['mcp_server_elapsed']['p50_ms']} / {s2td['mcp_server_elapsed']['p95_ms']} / {s2td['mcp_server_elapsed']['max_ms']} ms | {s2ti['mcp_server_elapsed']['p50_ms']} / {s2ti['mcp_server_elapsed']['p95_ms']} / {s2ti['mcp_server_elapsed']['max_ms']} ms |",
            f"| 60 uncached end-to-end p50 / p95 / max (gate: ≤1000/2000 ms) | {s2x['raw_http_latency']['p50_ms']} / {s2x['raw_http_latency']['p95_ms']} / {s2x['raw_http_latency']['max_ms']} ms (raw HTTP) | {s2td['mcp_http_latency']['p50_ms']} / {s2td['mcp_http_latency']['p95_ms']} / {s2td['mcp_http_latency']['max_ms']} ms | {s2ti['mcp_http_latency']['p50_ms']} / {s2ti['mcp_http_latency']['p95_ms']} / {s2ti['mcp_http_latency']['max_ms']} ms |",
            f"| Post-query daemon RSS | {s2x['post_query_rss_mb']} MiB | {s2td['post_query_rss_mb']} MiB | {s2ti['post_query_rss_mb']} MiB |",
            "",
        ])
    else:
        lines.extend([
            f"| Metric | {xerj_s2_label} (FAILED rc={s2x['ingest_rc']}) | TreeDB WAL-on (default exclusions) | TreeDB WAL-on (`--include-ext ...`) |",
            "| --- | ---: | ---: | ---: |",
            f"| Cold ingest wall time | FAILED in {s2x['ingest_s']} s (breaker={s2x['breaker_trips']}) | {s2td['ingest_s']} s ({s2td['ingest_mib_s']} MiB/s) | {s2ti['ingest_s']} s ({s2ti['ingest_mib_s']} MiB/s) |",
            f"| Peak ingest RSS | {s2x['peak_node_rss_mb']} MiB / {s2x['peak_client_rss_mb']} MiB | {s2td['peak_ingest_rss_mb']} MiB | {s2ti['peak_ingest_rss_mb']} MiB |",
            f"| Durable disk (WAL-excl) | {mib(s2x['disk_wal_excl_bytes'])} (partial) | {mib(s2td['disk_wal_excl_bytes'])} ({s2td['disk_ratio_wal_excl']}×) | {mib(s2ti['disk_wal_excl_bytes'])} ({s2ti['disk_ratio_wal_excl']}×) |",
            f"| 60 uncached hit rate | N/A | {s2td['mcp_hits_pct']}% | {s2ti['mcp_hits_pct']}% |",
            f"| 60 uncached server p50 / p95 / max | N/A | {s2td['mcp_server_elapsed']['p50_ms']} / {s2td['mcp_server_elapsed']['p95_ms']} / {s2td['mcp_server_elapsed']['max_ms']} ms | {s2ti['mcp_server_elapsed']['p50_ms']} / {s2ti['mcp_server_elapsed']['p95_ms']} / {s2ti['mcp_server_elapsed']['max_ms']} ms |",
            "",
        ])
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--xerj-bin", required=True, type=Path)
    ap.add_argument("--treedb-bin", required=True, type=Path)
    ap.add_argument("--corpus-dir", required=True, type=Path)
    ap.add_argument("--queries", required=True, type=Path)
    ap.add_argument("--work-dir", required=True, type=Path)
    ap.add_argument("--out-dir", required=True, type=Path)
    ap.add_argument("--idle-window-s", type=float, default=120.0)
    ap.add_argument("--keep-data", action="store_true")
    args = ap.parse_args()

    fs_type = check_not_tmpfs(args.work_dir)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    q_obj = json.loads(args.queries.read_text(encoding="utf-8"))
    queries: list[str] = []
    if isinstance(q_obj, dict):
        for k in ("cli", "raw", "mcp"):
            queries.extend(q_obj.get(k, []))
    else:
        queries = list(q_obj)

    full_files = sum(1 for p in args.corpus_dir.rglob("*") if p.is_file())
    full_bytes = du_bytes(args.corpus_dir)

    code_md_dir = args.work_dir / "corpus-code-md"
    cm_files, cm_bytes = build_code_md_parity_corpus(args.corpus_dir, code_md_dir)
    print(f"[node2] slice1 code+md: files={cm_files} bytes={cm_bytes:,}; slice2 full: files={full_files} bytes={full_bytes:,}; queries={len(queries)}", flush=True)

    print("[node2] running Slice 1 XERJ (+120s idle)...", flush=True)
    s1_xerj = run_xerj_slice(args.xerj_bin, code_md_dir, queries, args.work_dir, "code_md", 19410, cm_bytes, measure_idle=True, idle_window_s=args.idle_window_s, mem_cap_mb=2048)
    print("[node2] Slice 1 XERJ done:", s1_xerj["ingest_s"], "s, disk_ratio=", s1_xerj["disk_ratio_wal_excl"], "idle=", s1_xerj.get("idle_budget"), flush=True)

    print("[node2] running Slice 1 TreeDB WAL-on (+2x120s idle)...", flush=True)
    s1_treedb = run_treedb_slice(args.treedb_bin, code_md_dir, queries, args.work_dir, "code_md", 19420, cm_bytes, extra_flags=[], measure_idle=True, idle_window_s=args.idle_window_s)
    print("[node2] Slice 1 TreeDB done:", s1_treedb["ingest_s"], "s, disk_ratio=", s1_treedb["disk_ratio_wal_excl"], "idle_nw=", s1_treedb["idle_budget_no_watch"], "idle_w=", s1_treedb["idle_budget_watch"], flush=True)

    print("[node2] running Slice 2 Full 200MB XERJ (2048 MiB smoke cap)...", flush=True)
    s2_xerj_2048 = run_xerj_slice(args.xerj_bin, args.corpus_dir, queries, args.work_dir, "full_200mb_2048", 19430, full_bytes, measure_idle=False, idle_window_s=0, mem_cap_mb=2048)
    print("[node2] Slice 2 XERJ (2048) done: ok=", s2_xerj_2048["ingest_ok"], "rc=", s2_xerj_2048["ingest_rc"], "breaker=", s2_xerj_2048["breaker_trips"], flush=True)

    s2_xerj_3072 = None
    if not s2_xerj_2048["ingest_ok"]:
        print("[node2] running Slice 2 Full 200MB XERJ retry (3072 MiB cap)...", flush=True)
        s2_xerj_3072 = run_xerj_slice(args.xerj_bin, args.corpus_dir, queries, args.work_dir, "full_200mb_3072", 19435, full_bytes, measure_idle=False, idle_window_s=0, mem_cap_mb=3072)
        print("[node2] Slice 2 XERJ (3072) done: ok=", s2_xerj_3072["ingest_ok"], "rc=", s2_xerj_3072["ingest_rc"], "breaker=", s2_xerj_3072["breaker_trips"], flush=True)

    print("[node2] running Slice 2 Full 200MB TreeDB WAL-on (default exclusions)...", flush=True)
    s2_tdef = run_treedb_slice(args.treedb_bin, args.corpus_dir, queries, args.work_dir, "full_200mb_default", 19440, full_bytes, extra_flags=[], measure_idle=False, idle_window_s=0)
    print("[node2] Slice 2 TreeDB default done:", s2_tdef["ingest_s"], "s, disk_ratio=", s2_tdef["disk_ratio_wal_excl"], flush=True)

    print("[node2] running Slice 2 Full 200MB TreeDB WAL-on (--include-ext all)...", flush=True)
    s2_tall = run_treedb_slice(
        args.treedb_bin, args.corpus_dir, queries, args.work_dir, "full_200mb_all", 19450, full_bytes,
        extra_flags=["--include-ext", "json,jsonl,csv,log,yaml,html", "--max-file-bytes", str(16 * 1024 * 1024)],
        measure_idle=False, idle_window_s=0,
    )
    print("[node2] Slice 2 TreeDB all done:", s2_tall["ingest_s"], "s, disk_ratio=", s2_tall["disk_ratio_wal_excl"], flush=True)

    rep = {
        "benchmark": "perf-gate-smoke-200mb-and-idle-budget",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "hostname": platform.node(),
            "machine": platform.machine(),
            "cpus": os.cpu_count(),
            "fs_type": fs_type,
        },
        "corpus_code_md": {"files": cm_files, "bytes": cm_bytes},
        "corpus_full": {"source": "xerj-org/xerj@v1.0.0-rc.105 gen_corpus.py --size-mb 200 --seed 2421", "files": full_files, "bytes": full_bytes},
        "slice1_code_md": {"xerj": s1_xerj, "treedb": s1_treedb},
        "slice2_full_200mb": {
            "xerj_2048mb": s2_xerj_2048,
            "xerj_3072mb": s2_xerj_3072,
            "treedb_default": s2_tdef,
            "treedb_include_all": s2_tall,
        },
    }
    (args.out_dir / "results.json").write_text(json.dumps(rep, indent=2) + "\n", encoding="utf-8")
    md = format_markdown(rep)
    (args.out_dir / "README.md").write_text(md + "\n", encoding="utf-8")
    print("\n" + md, flush=True)

    if not args.keep_data:
        for p in args.work_dir.glob("data-*"):
            shutil.rmtree(p, ignore_errors=True)
        for p in args.work_dir.glob("home-*"):
            shutil.rmtree(p, ignore_errors=True)
        for p in args.work_dir.glob("state-*"):
            shutil.rmtree(p, ignore_errors=True)
        shutil.rmtree(code_md_dir, ignore_errors=True)


if __name__ == "__main__":
    main()
