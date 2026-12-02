#!/usr/bin/env python3
"""
Reproducible bare-metal head-to-head benchmark:
  treedb-repo-mcp vs. CodeGraph (colbymchenry/codegraph) vs. CodeDB (justrach/codedb)
  vs. XERJ (xerj-org/xerj) vs. codebase-memory-mcp (DeusData/codebase-memory-mcp)

Supports incremental single-engine runs via --engines <list> --merge-into <results.json>
so adding a new competitor or re-benchmarking TreeDB never re-runs other engines.
"""

import argparse
import copy
import http.client
import json
import os
import platform
import re
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

VALID_ENGINES = ("treedb", "codegraph", "codedb", "xerj", "codebase_memory")
ENGINE_TOOL_KEYS = {
    "treedb": ("treedb", "treedb_warm_cli", "treedb_thin_cli", "treedb_warm_rpc"),
    "codegraph": ("codegraph",),
    "codedb": ("codedb",),
    "xerj": ("xerj", "xerj_warm_rpc"),
    "codebase_memory": ("codebase_memory", "codebase_memory_mcp_rpc"),
}

MAX_RSS_RE = re.compile(r"Maximum resident set size \(kbytes\):\s*(\d+)")


def find_descendants(root_pid: int):
    out = []
    q = [root_pid]
    while q:
        pid = q.pop()
        try:
            for tid in os.listdir(f"/proc/{pid}/task"):
                with open(f"/proc/{pid}/task/{tid}/children", "r", encoding="utf-8") as fh:
                    for c in fh.read().split():
                        cp = int(c)
                        out.append(cp)
                        q.append(cp)
        except OSError:
            pass
    return out


def run_timed(cmd, cwd=None, env=None, timeout=600, track_proc_peaks=False):
    full_cmd = ["/usr/bin/time", "-v"] + cmd
    t0 = time.perf_counter()
    if not track_proc_peaks:
        proc = subprocess.run(
            full_cmd,
            cwd=cwd,
            env=env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=timeout,
        )
        elapsed_s = time.perf_counter() - t0
        m = MAX_RSS_RE.search(proc.stderr)
        rss_mib = (int(m.group(1)) / 1024.0) if m else None
        return {
            "returncode": proc.returncode,
            "elapsed_s": elapsed_s,
            "peak_rss_mib": rss_mib,
            "stdout": proc.stdout,
            "stderr": proc.stderr,
        }

    with tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as out_f, \
         tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as err_f:
        p = subprocess.Popen(
            full_cmd,
            cwd=cwd,
            env=env,
            stdout=out_f,
            stderr=err_f,
            start_new_session=True,
        )
        peaks = {"VmHWM": 0.0, "VmRSS": 0.0, "RssAnon": 0.0, "RssFile": 0.0}
        deadline = t0 + timeout
        while p.poll() is None:
            if time.perf_counter() > deadline:
                for cp in reversed(find_descendants(p.pid)):
                    try:
                        os.kill(cp, signal.SIGKILL)
                    except OSError:
                        pass
                try:
                    os.killpg(os.getpgid(p.pid), signal.SIGKILL)
                except OSError:
                    pass
                try:
                    p.kill()
                except OSError:
                    pass
                try:
                    p.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    pass
                raise subprocess.TimeoutExpired(full_cmd, timeout)
            for cp in find_descendants(p.pid):
                st = read_proc_rss_mib(cp)
                for k in peaks:
                    if st.get(k, 0.0) > peaks[k]:
                        peaks[k] = st[k]
            time.sleep(0.05)
        elapsed_s = time.perf_counter() - t0
        p.wait()
        out_f.seek(0)
        err_f.seek(0)
        stdout = out_f.read()
        stderr = err_f.read()
    m = MAX_RSS_RE.search(stderr)
    rss_mib = (int(m.group(1)) / 1024.0) if m else None
    return {
        "returncode": p.returncode,
        "elapsed_s": elapsed_s,
        "peak_rss_mib": rss_mib,
        "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
        "stdout": stdout,
        "stderr": stderr,
    }


def dir_size_mib(path: Path) -> float:
    if not path.exists():
        return 0.0
    total = 0
    for root, _, files in os.walk(path):
        for fn in files:
            p = os.path.join(root, fn)
            try:
                total += os.path.getsize(p)
            except OSError:
                pass
    return round(total / (1024 * 1024), 2)


def percentile(values, p):
    if not values:
        return None
    s = sorted(values)
    k = (len(s) - 1) * (p / 100.0)
    f = int(k)
    c = min(f + 1, len(s) - 1)
    if f == c:
        return round(s[f], 2)
    return round(s[f] + (s[c] - s[f]) * (k - f), 2)


def bench_query(cmd, cwd=None, env=None, warmup=2, iters=15, timeout=60):
    last_stdout = ""
    for _ in range(warmup):
        r = run_timed(cmd, cwd=cwd, env=env, timeout=timeout)
        if r["returncode"] != 0:
            return {
                "ok": False,
                "error": r["stderr"][-400:],
                "p50_ms": None,
                "p95_ms": None,
                "peak_rss_mib": r["peak_rss_mib"],
            }
        last_stdout = r["stdout"]

    times_ms = []
    rss_vals = []
    for _ in range(iters):
        r = run_timed(cmd, cwd=cwd, env=env, timeout=timeout)
        if r["returncode"] != 0:
            return {
                "ok": False,
                "error": r["stderr"][-400:],
                "p50_ms": None,
                "p95_ms": None,
                "peak_rss_mib": r["peak_rss_mib"],
            }
        times_ms.append(r["elapsed_s"] * 1000.0)
        if r["peak_rss_mib"] is not None:
            rss_vals.append(r["peak_rss_mib"])
        last_stdout = r["stdout"]

    return {
        "ok": True,
        "p50_ms": percentile(times_ms, 50),
        "p95_ms": percentile(times_ms, 95),
        "min_ms": round(min(times_ms), 2),
        "peak_rss_mib": round(max(rss_vals), 2) if rss_vals else None,
        "stdout_bytes": len(last_stdout.encode("utf-8", errors="ignore")),
        "non_empty": len(last_stdout.strip()) > 0,
    }


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, sock_path: str, timeout: int = 30):
        super().__init__("localhost", timeout=timeout)
        self.sock_path = sock_path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(self.timeout)
        s.connect(self.sock_path)
        self.sock = s


def bench_unix_rpc(sock_path: str, endpoint: str, payload: dict, warmup: int = 3, iters: int = 15):
    body = json.dumps(payload).encode("utf-8")
    conn = UnixHTTPConnection(sock_path, timeout=30)
    headers = {"Content-Type": "application/json"}
    last_resp = b""
    try:
        for _ in range(warmup):
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            if resp.status != 200:
                return {
                    "ok": False,
                    "status": resp.status,
                    "error": last_resp.decode("utf-8", "ignore")[:300],
                    "p50_ms": None,
                    "p95_ms": None,
                }
        times_ms = []
        for _ in range(iters):
            t0 = time.perf_counter()
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            dt = (time.perf_counter() - t0) * 1000.0
            if resp.status != 200:
                return {
                    "ok": False,
                    "status": resp.status,
                    "error": last_resp.decode("utf-8", "ignore")[:300],
                    "p50_ms": None,
                    "p95_ms": None,
                }
            times_ms.append(dt)
    finally:
        conn.close()
    text = last_resp.decode("utf-8", "ignore")
    return {
        "ok": True,
        "p50_ms": percentile(times_ms, 50),
        "p95_ms": percentile(times_ms, 95),
        "min_ms": round(min(times_ms), 3),
        "stdout_bytes": len(last_resp),
        "non_empty": len(text.strip()) > 0,
        "_last_stdout": text,
    }


def bench_http_rpc(host: str, port: int, endpoint: str, payload: dict, warmup: int = 3, iters: int = 15):
    body = json.dumps(payload).encode("utf-8")
    conn = http.client.HTTPConnection(host, port, timeout=30)
    headers = {"Content-Type": "application/json"}
    last_resp = b""
    try:
        for _ in range(warmup):
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            if resp.status != 200:
                return {
                    "ok": False,
                    "status": resp.status,
                    "error": last_resp.decode("utf-8", "ignore")[:300],
                    "p50_ms": None,
                    "p95_ms": None,
                }
        times_ms = []
        for _ in range(iters):
            t0 = time.perf_counter()
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            dt = (time.perf_counter() - t0) * 1000.0
            if resp.status != 200:
                return {
                    "ok": False,
                    "status": resp.status,
                    "error": last_resp.decode("utf-8", "ignore")[:300],
                    "p50_ms": None,
                    "p95_ms": None,
                }
            times_ms.append(dt)
    finally:
        conn.close()
    text = last_resp.decode("utf-8", "ignore")
    return {
        "ok": True,
        "p50_ms": percentile(times_ms, 50),
        "p95_ms": percentile(times_ms, 95),
        "min_ms": round(min(times_ms), 3),
        "stdout_bytes": len(last_resp),
        "non_empty": len(text.strip()) > 0,
        "_last_stdout": text,
    }


def wait_for_http(host: str, port: int, timeout_s: float = 20.0) -> bool:
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        try:
            conn = http.client.HTTPConnection(host, port, timeout=1.0)
            conn.request("GET", "/")
            resp = conn.getresponse()
            resp.read()
            conn.close()
            if resp.status < 500:
                return True
        except Exception:
            pass
        time.sleep(0.05)
    return False


def read_proc_rss_mib(pid: int) -> dict:
    out = {}
    try:
        for line in Path(f"/proc/{pid}/status").read_text().splitlines():
            if line.startswith(("VmRSS:", "VmHWM:", "RssAnon:", "RssFile:")):
                k, v = line.split(":", 1)
                out[k] = round(int(v.strip().split()[0]) / 1024.0, 2)
    except OSError:
        pass
    return out


def wait_for_socket(sock_path: str, timeout_s: float = 15.0) -> bool:
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if os.path.exists(sock_path):
            try:
                s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                s.settimeout(0.5)
                s.connect(sock_path)
                s.close()
                return True
            except OSError:
                pass
        time.sleep(0.05)
    return False


def git_clone_clean(src: str, dst: Path, checkout_sha: str = ""):
    if dst.exists():
        shutil.rmtree(dst)
    subprocess.run(
        ["git", "clone", "--quiet", src, str(dst)],
        check=True,
    )
    if checkout_sha:
        subprocess.run(
            ["git", "-C", str(dst), "checkout", "--quiet", checkout_sha],
            check=True,
        )


def read_cgroup_rel(pid: int):
    try:
        with open(f"/proc/{pid}/cgroup", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("0::"):
                    return line.strip()[3:]
    except OSError:
        pass
    return None


def read_cgroup_procs(pid: int):
    rel = read_cgroup_rel(pid)
    if not rel:
        return []
    out = []
    try:
        for line in Path(f"/sys/fs/cgroup{rel}/cgroup.procs").read_text().splitlines():
            s = line.strip()
            if s.isdigit():
                out.append(int(s))
    except OSError:
        pass
    return out


def read_cgroup_peak_mib(pid: int):
    rel = read_cgroup_rel(pid)
    if not rel:
        return None
    try:
        p = Path(f"/sys/fs/cgroup{rel}/memory.peak")
        if p.exists():
            return round(int(p.read_text().strip()) / (1024.0 * 1024.0), 2)
    except OSError:
        pass
    return None


def run_timed_scoped(cmd, cwd=None, env=None, timeout=1800):
    """Run cmd inside a transient systemd-run --user --scope (no memory limit) so detached workers
    are captured by cgroup memory.peak and cgroup.procs VmHWM polling."""
    if not shutil.which("systemd-run"):
        return run_timed(cmd, cwd=cwd, env=env, timeout=timeout, track_proc_peaks=True)
    unit_name = f"bench-cmp-{uuid.uuid4().hex[:10]}.scope"
    full_cmd = ["systemd-run", "--user", "--scope", "--quiet", "--unit", unit_name, "--", "/usr/bin/time", "-v"] + cmd
    t0 = time.perf_counter()
    with tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as out_f, \
         tempfile.TemporaryFile(mode="w+", encoding="utf-8", errors="replace") as err_f:
        p = subprocess.Popen(full_cmd, cwd=cwd, env=env, stdout=out_f, stderr=err_f, start_new_session=True)
        peaks = {"VmHWM": 0.0, "VmRSS": 0.0, "RssAnon": 0.0, "RssFile": 0.0}
        cg_peak = 0.0
        deadline = t0 + timeout
        try:
            while p.poll() is None:
                if time.perf_counter() > deadline:
                    p.kill()
                    raise subprocess.TimeoutExpired(full_cmd, timeout)
                pids = set(find_descendants(p.pid))
                for cp in list(pids):
                    pids.update(read_cgroup_procs(cp))
                for cp in pids:
                    st = read_proc_rss_mib(cp)
                    for k in peaks:
                        if st.get(k, 0.0) > peaks[k]:
                            peaks[k] = st[k]
                    cg = read_cgroup_peak_mib(cp)
                    if cg and cg > cg_peak:
                        cg_peak = cg
                time.sleep(0.05)
            p.wait()
        finally:
            try:
                subprocess.run(["systemctl", "--user", "stop", unit_name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
            except Exception:
                pass
        elapsed_s = time.perf_counter() - t0
        out_f.seek(0)
        err_f.seek(0)
        stdout = out_f.read()
        stderr = err_f.read()
    m = MAX_RSS_RE.search(stderr)
    ru_rss = round(int(m.group(1)) / 1024.0, 2) if m else None
    peak_rss = max([v for v in (ru_rss, peaks.get("VmHWM"), cg_peak) if v]) if any((ru_rss, peaks.get("VmHWM"), cg_peak)) else None
    return {
        "returncode": p.returncode,
        "elapsed_s": elapsed_s,
        "peak_rss_mib": round(peak_rss, 2) if peak_rss else None,
        "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
        "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
        "stdout": stdout,
        "stderr": stderr,
    }


def stop_cbm_daemon(cbm_bin: str, cbm_env: dict):
    try:
        subprocess.run(
            [cbm_bin, "daemon", "stop"],
            env=cbm_env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
    except Exception:
        pass


class MCPStdioClient:
    def __init__(self, cmd, env=None):
        self.proc = subprocess.Popen(
            cmd,
            env=env,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
            start_new_session=True,
        )
        self._id = 0

    def _next_id(self):
        self._id += 1
        return self._id

    def rpc(self, method: str, params: dict = None):
        req = {"jsonrpc": "2.0", "id": self._next_id(), "method": method}
        if params is not None:
            req["params"] = params
        self.proc.stdin.write(json.dumps(req) + "\n")
        self.proc.stdin.flush()
        line = self.proc.stdout.readline()
        if not line:
            err = self.proc.stderr.read() if self.proc.stderr else ""
            raise RuntimeError(f"MCP stdio EOF on {method}: {err[-400:]}")
        return json.loads(line)

    def notify(self, method: str, params: dict = None):
        req = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            req["params"] = params
        self.proc.stdin.write(json.dumps(req) + "\n")
        self.proc.stdin.flush()

    def initialize(self):
        resp = self.rpc(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "treedb-bench", "version": "1.0"},
            },
        )
        self.notify("notifications/initialized")
        return resp

    def call_tool(self, name: str, arguments: dict):
        return self.rpc("tools/call", {"name": name, "arguments": arguments})

    def close(self):
        try:
            if self.proc.stdin:
                self.proc.stdin.close()
        except Exception:
            pass
        if self.proc.poll() is None:
            try:
                os.killpg(os.getpgid(self.proc.pid), signal.SIGTERM)
            except OSError:
                self.proc.terminate()
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(os.getpgid(self.proc.pid), signal.SIGKILL)
                except OSError:
                    self.proc.kill()
                self.proc.wait()


def bench_mcp_stdio(client: MCPStdioClient, tool_name: str, arguments: dict, warmup: int = 3, iters: int = 15):
    last_text = ""
    for _ in range(warmup):
        resp = client.call_tool(tool_name, arguments)
        if "error" in resp or resp.get("result", {}).get("isError"):
            return {"ok": False, "error": json.dumps(resp)[:400], "p50_ms": None, "p95_ms": None}
        last_text = json.dumps(resp.get("result", {}))
    times_ms = []
    for _ in range(iters):
        t0 = time.perf_counter()
        resp = client.call_tool(tool_name, arguments)
        dt = (time.perf_counter() - t0) * 1000.0
        if "error" in resp or resp.get("result", {}).get("isError"):
            return {"ok": False, "error": json.dumps(resp)[:400], "p50_ms": None, "p95_ms": None}
        times_ms.append(dt)
        last_text = json.dumps(resp.get("result", {}))
    return {
        "ok": True,
        "p50_ms": percentile(times_ms, 50),
        "p95_ms": percentile(times_ms, 95),
        "min_ms": round(min(times_ms), 3),
        "stdout_bytes": len(last_text.encode("utf-8", errors="ignore")),
        "non_empty": len(last_text.strip()) > 0,
        "_last_stdout": last_text,
    }


def merge_compare_results(existing: dict, new_results: dict, selected_engines: list) -> dict:
    merged = copy.deepcopy(existing)
    merged.setdefault("versions", {})
    for eng in selected_engines:
        if eng in new_results.get("versions", {}):
            merged["versions"][eng] = new_results["versions"][eng]
    merged["last_merged_engines"] = list(selected_engines)
    merged["last_merged_utc"] = new_results["host"]["timestamp_utc"]

    existing_by_name = {c["corpus"]["name"]: c for c in merged.setdefault("corpora", [])}
    for new_c in new_results.get("corpora", []):
        cname = new_c["corpus"]["name"]
        if cname not in existing_by_name:
            merged["corpora"].append(copy.deepcopy(new_c))
            existing_by_name[cname] = merged["corpora"][-1]
        else:
            target_tools = existing_by_name[cname].setdefault("tools", {})
            for tool_key, tool_val in new_c.get("tools", {}).items():
                target_tools[tool_key] = copy.deepcopy(tool_val)
    return merged


def add_unindexed_branch_commit(repo_dir: Path, pkg_rel: str, pkg_name: str, target_sym: str):
    env = os.environ.copy()
    env.update(
        {
            "GIT_AUTHOR_NAME": "Bench",
            "GIT_AUTHOR_EMAIL": "bench@treedb.dev",
            "GIT_COMMITTER_NAME": "Bench",
            "GIT_COMMITTER_EMAIL": "bench@treedb.dev",
        }
    )
    subprocess.run(["git", "-C", str(repo_dir), "checkout", "-q", "-b", "bench-freshness"], check=True, env=env)
    new_file = repo_dir / pkg_rel
    new_file.write_text(
        f"package {pkg_name}\n\n"
        f"// BenchFreshnessBranchCaller is committed on a feature branch without re-indexing.\n"
        f"func BenchFreshnessBranchCaller() {{ _ = {target_sym} }}\n"
        f"func BenchFreshnessBranchCallSite() {{ {target_sym}() }}\n",
        encoding="utf-8",
    )
    subprocess.run(["git", "-C", str(repo_dir), "add", pkg_rel], check=True, env=env)
    subprocess.run(["git", "-C", str(repo_dir), "commit", "-q", "-m", "bench: add unindexed branch caller"], check=True, env=env)


def add_extra_unindexed_branch_commit(repo_dir: Path, pkg_rel: str, pkg_name: str, target_sym: str, suffix: int):
    env = os.environ.copy()
    env.update(
        {
            "GIT_AUTHOR_NAME": "Bench",
            "GIT_AUTHOR_EMAIL": "bench@treedb.dev",
            "GIT_COMMITTER_NAME": "Bench",
            "GIT_COMMITTER_EMAIL": "bench@treedb.dev",
        }
    )
    new_file = repo_dir / pkg_rel
    extra_lines = "\n".join(
        f"func BenchFreshnessBranchCallSite{i}() {{ {target_sym}() }}" for i in range(2, suffix + 1)
    )
    new_file.write_text(
        f"package {pkg_name}\n\n"
        f"// BenchFreshnessBranchCaller is committed on a feature branch without re-indexing.\n"
        f"func BenchFreshnessBranchCaller() {{ _ = {target_sym} }}\n"
        f"func BenchFreshnessBranchCallSite() {{ {target_sym}() }}\n"
        f"{extra_lines}\n",
        encoding="utf-8",
    )
    subprocess.run(["git", "-C", str(repo_dir), "add", pkg_rel], check=True, env=env)
    subprocess.run(["git", "-C", str(repo_dir), "commit", "-q", "-m", f"bench: add unindexed branch caller {suffix}"], check=True, env=env)


def stop_codedb_daemon(cdb_bin: str, cdb_env: dict):
    try:
        subprocess.run(
            [cdb_bin, "daemon", "stop", "--no-telemetry"],
            env=cdb_env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=5,
        )
    except Exception:
        pass


def strip_internal_keys(qmap: dict) -> dict:
    cleaned = {}
    for k, v in qmap.items():
        if isinstance(v, dict):
            cleaned[k] = {ik: iv for ik, iv in v.items() if not ik.startswith("_")}
        else:
            cleaned[k] = v
    return cleaned


def run_corpus(corpus_cfg, bins, work_root: Path, iters: int, selected_engines=None, pinned_sha: str = ""):
    if selected_engines is None:
        selected_engines = [e for e in VALID_ENGINES if bins.get(e)]
    selected_set = set(selected_engines)
    name = corpus_cfg["name"]
    src = corpus_cfg["src"]
    sym = corpus_cfg["symbol"]
    path_from = corpus_cfg["callpath_from"]
    path_to = corpus_cfg["callpath_to"]
    phrase = corpus_cfg["phrase"]
    fresh_rel = corpus_cfg["fresh_file"]
    fresh_pkg = corpus_cfg["fresh_pkg"]

    c_root = work_root / name
    if c_root.exists():
        shutil.rmtree(c_root)
    c_root.mkdir(parents=True)

    # Create isolated clean git clones ONLY for the selected engines, pinned to pinned_sha when merging.
    ref_repo = None
    repo_tdb = c_root / "repo_treedb"
    repo_cg = c_root / "repo_codegraph"
    repo_cdb = c_root / "repo_codedb"
    if "treedb" in selected_set:
        git_clone_clean(src, repo_tdb, checkout_sha=pinned_sha)
        ref_repo = ref_repo or repo_tdb
    if "codegraph" in selected_set:
        git_clone_clean(src, repo_cg, checkout_sha=pinned_sha)
        ref_repo = ref_repo or repo_cg
    if "codedb" in selected_set:
        git_clone_clean(src, repo_cdb, checkout_sha=pinned_sha)
        ref_repo = ref_repo or repo_cdb

    repo_xerj = c_root / "repo_xerj"
    if "xerj" in selected_set and bins.get("xerj"):
        git_clone_clean(src, repo_xerj, checkout_sha=pinned_sha)
        ref_repo = ref_repo or repo_xerj

    repo_cbm = c_root / "repo_cbm"
    if "codebase_memory" in selected_set and bins.get("codebase_memory"):
        git_clone_clean(src, repo_cbm, checkout_sha=pinned_sha)
        ref_repo = ref_repo or repo_cbm

    if ref_repo is None:
        ref_repo = Path(src)

    tracked = subprocess.check_output(["git", "-C", str(ref_repo), "ls-files"], text=True).splitlines()
    corpus_info = {
        "name": name,
        "tracked_files": len(tracked),
        "head_sha": subprocess.check_output(["git", "-C", str(ref_repo), "rev-parse", "--short", "HEAD"], text=True).strip(),
        "symbol": sym,
        "callpath": f"{path_from} -> {path_to}",
        "phrase": phrase,
    }

    out = {"corpus": corpus_info, "tools": {}}

    # ---- 1. TreeDB (treedb-repo-mcp): Cold Direct + Warm Daemon CLI + Warm Unix-Socket RPC ----
    if "treedb" in selected_set:
        tdb_data = c_root / "data_treedb"
        tdb_bin = bins["treedb"]
        tdb_idx = run_timed([tdb_bin, "sync", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--no-github"], track_proc_peaks=True)
        tdb_disk = dir_size_mib(tdb_data)

        # 1a. Cold Direct CLI (--direct bypasses any daemon socket)
        tdb_cold_queries = {
            "symbol": bench_query([tdb_bin, "query", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--target", "symbol", "--defs-only", sym], iters=iters),
            "callers": bench_query([tdb_bin, "graph", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "callers", "--symbol", sym], iters=iters),
            "impact_or_explain": bench_query([tdb_bin, "graph", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "blast_radius", "--depth", "2", "--symbol", sym], iters=iters),
            "callpath": bench_query([tdb_bin, "graph", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "call_path", "--symbol", path_from, "--target", path_to], iters=iters),
            "search": bench_query([tdb_bin, "query", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--target", "phrase", phrase], iters=iters),
        }

        # 1b & 1c. Warm Daemon CLI & Warm Persistent Unix-Socket RPC
        sock_path = str(c_root / "tdb.sock")
        if os.path.exists(sock_path):
            os.unlink(sock_path)
        daemon_proc = subprocess.Popen(
            [
                tdb_bin,
                "daemon",
                "--repo",
                str(repo_tdb),
                "--data-dir",
                str(tdb_data),
                "--socket",
                sock_path,
                "--no-watch",
                "--git-poll",
                "0",
                "--gh-poll",
                "0",
                "--no-github",
                "--skip-initial-sync",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        warm_cli_queries = {}
        thin_cli_queries = {}
        warm_rpc_queries = {}
        daemon_rss = {}
        warm_cli_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
        thin_cli_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
        warm_rpc_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
        tdb_cli_bin = bins.get("treedb_cli")
        try:
            if not wait_for_socket(sock_path, timeout_s=20.0):
                raise RuntimeError(f"treedb daemon socket did not become ready at {sock_path}")

            warm_cli_queries = {
                "symbol": bench_query([tdb_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "symbol", "--defs-only", sym], iters=iters),
                "callers": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym], iters=iters),
                "impact_or_explain": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "blast_radius", "--depth", "2", "--symbol", sym], iters=iters),
                "callpath": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "call_path", "--symbol", path_from, "--target", path_to], iters=iters),
                "search": bench_query([tdb_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "phrase", phrase], iters=iters),
            }
            if tdb_cli_bin:
                thin_cli_queries = {
                    "symbol": bench_query([tdb_cli_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "symbol", "--defs-only", sym], iters=iters),
                    "callers": bench_query([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym], iters=iters),
                    "impact_or_explain": bench_query([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "blast_radius", "--depth", "2", "--symbol", sym], iters=iters),
                    "callpath": bench_query([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "call_path", "--symbol", path_from, "--target", path_to], iters=iters),
                    "search": bench_query([tdb_cli_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "phrase", phrase], iters=iters),
                }
            warm_rpc_queries = {
                "symbol": bench_unix_rpc(sock_path, "/cli/query", {"target": "symbol", "query": sym, "defs_only": True, "top_k": 10}, iters=iters),
                "callers": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "top_k": 25}, iters=iters),
                "impact_or_explain": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "blast_radius", "depth": 2, "top_k": 25}, iters=iters),
                "callpath": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": path_from, "target": path_to, "mode": "call_path"}, iters=iters),
                "search": bench_unix_rpc(sock_path, "/cli/query", {"target": "phrase", "query": phrase, "collection": "repo", "top_k": 10}, iters=iters),
            }
            daemon_rss = read_proc_rss_mib(daemon_proc.pid)

            add_unindexed_branch_commit(repo_tdb, fresh_rel, fresh_pkg, sym)
            w_rpc_cold = bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "ref": "HEAD", "top_k": 25}, warmup=0, iters=1)
            w_rpc_out = w_rpc_cold.get("_last_stdout", "")
            w_rpc_cached = bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "ref": "HEAD", "top_k": 25}, warmup=1, iters=min(iters, 10))
            warm_rpc_fresh = {
                "found_new_caller": "BenchFreshnessBranchCallSite" in w_rpc_out,
                "elapsed_ms": w_rpc_cold.get("p50_ms"),
                "cached_overlay_p50_ms": w_rpc_cached.get("p50_ms"),
                "drift_false_proven": ('"drift":false' in w_rpc_out) or ('"drift": false' in w_rpc_out),
            }

            add_extra_unindexed_branch_commit(repo_tdb, fresh_rel, fresh_pkg, sym, 2)
            w_cli_f = run_timed([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym, "--ref", "HEAD"])
            warm_cli_fresh = {
                "found_new_caller": "BenchFreshnessBranchCallSite2" in w_cli_f["stdout"],
                "elapsed_ms": round(w_cli_f["elapsed_s"] * 1000.0, 2),
                "drift_false_proven": '"drift": false' in w_cli_f["stdout"],
            }

            if tdb_cli_bin:
                add_extra_unindexed_branch_commit(repo_tdb, fresh_rel, fresh_pkg, sym, 3)
                t_cli_f = run_timed([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym, "--ref", "HEAD"])
                if t_cli_f["returncode"] != 0:
                    thin_cli_fresh = {
                        "ok": False,
                        "returncode": t_cli_f["returncode"],
                        "stderr": t_cli_f["stderr"].strip()[:500],
                        "found_new_caller": False,
                        "elapsed_ms": round(t_cli_f["elapsed_s"] * 1000.0, 2),
                        "drift_false_proven": False,
                    }
                else:
                    thin_cli_fresh = {
                        "ok": True,
                        "found_new_caller": "BenchFreshnessBranchCallSite3" in t_cli_f["stdout"],
                        "elapsed_ms": round(t_cli_f["elapsed_s"] * 1000.0, 2),
                        "drift_false_proven": ('"drift":false' in t_cli_f["stdout"]) or ('"drift": false' in t_cli_f["stdout"]),
                    }
        finally:
            daemon_proc.terminate()
            try:
                daemon_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                daemon_proc.kill()
                daemon_proc.wait()

        tdb_cold_fresh = run_timed([tdb_bin, "graph", "--direct", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "callers", "--symbol", sym, "--ref", "HEAD"])

        out["tools"]["treedb"] = {
            "index_ok": tdb_idx["returncode"] == 0,
            "cold_index_s": round(tdb_idx["elapsed_s"], 3),
            "index_peak_rss_mib": round(tdb_idx["peak_rss_mib"], 2) if tdb_idx["peak_rss_mib"] else None,
            "index_proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
            "disk_mib": tdb_disk,
            "queries": tdb_cold_queries,
            "branch_freshness_without_reindex": {
                "found_new_caller": "BenchFreshnessBranchCallSite" in tdb_cold_fresh["stdout"],
                "elapsed_ms": round(tdb_cold_fresh["elapsed_s"] * 1000.0, 2),
                "drift_false_proven": '"drift": false' in tdb_cold_fresh["stdout"],
            },
        }
        out["tools"]["treedb_warm_cli"] = {
            "index_ok": tdb_idx["returncode"] == 0,
            "cold_index_s": round(tdb_idx["elapsed_s"], 3),
            "index_peak_rss_mib": round(tdb_idx["peak_rss_mib"], 2) if tdb_idx["peak_rss_mib"] else None,
            "index_proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
            "disk_mib": tdb_disk,
            "daemon_rss_mib": daemon_rss,
            "queries": warm_cli_queries,
            "branch_freshness_without_reindex": warm_cli_fresh,
        }
        if tdb_cli_bin:
            out["tools"]["treedb_thin_cli"] = {
                "index_ok": tdb_idx["returncode"] == 0,
                "cold_index_s": round(tdb_idx["elapsed_s"], 3),
                "index_peak_rss_mib": round(tdb_idx["peak_rss_mib"], 2) if tdb_idx["peak_rss_mib"] else None,
                "index_proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
                "disk_mib": tdb_disk,
                "daemon_rss_mib": daemon_rss,
                "queries": thin_cli_queries,
                "branch_freshness_without_reindex": thin_cli_fresh,
            }
        out["tools"]["treedb_warm_rpc"] = {
            "index_ok": tdb_idx["returncode"] == 0,
            "cold_index_s": round(tdb_idx["elapsed_s"], 3),
            "index_peak_rss_mib": round(tdb_idx["peak_rss_mib"], 2) if tdb_idx["peak_rss_mib"] else None,
            "index_proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
            "disk_mib": tdb_disk,
            "daemon_rss_mib": daemon_rss,
            "queries": strip_internal_keys(warm_rpc_queries),
            "branch_freshness_without_reindex": warm_rpc_fresh,
        }

    # ---- 2. CodeGraph (colbymchenry/codegraph) ----
    if "codegraph" in selected_set:
        cg_bin = bins["codegraph"]
        cg_idx = run_timed([cg_bin, "init", "-y", "--local-only", str(repo_cg)], track_proc_peaks=True)
        cg_disk = dir_size_mib(repo_cg / ".codegraph")
        cg_queries = {
            "symbol": bench_query([cg_bin, "node", "-p", str(repo_cg), sym], cwd=str(repo_cg), iters=iters),
            "callers": bench_query([cg_bin, "callers", "-p", str(repo_cg), sym], cwd=str(repo_cg), iters=iters),
            "impact_or_explain": bench_query([cg_bin, "impact", "-p", str(repo_cg), "-d", "2", "-j", sym], cwd=str(repo_cg), iters=iters),
            "callpath": bench_query([cg_bin, "explore", "-p", str(repo_cg), f"{path_from} to {path_to}"], cwd=str(repo_cg), iters=iters),
            "search": bench_query([cg_bin, "query", "-p", str(repo_cg), phrase], cwd=str(repo_cg), iters=iters),
        }
        add_unindexed_branch_commit(repo_cg, fresh_rel, fresh_pkg, sym)
        cg_fresh = run_timed([cg_bin, "callers", "-p", str(repo_cg), sym], cwd=str(repo_cg))
        out["tools"]["codegraph"] = {
            "index_ok": cg_idx["returncode"] == 0,
            "cold_index_s": round(cg_idx["elapsed_s"], 3),
            "index_peak_rss_mib": round(cg_idx["peak_rss_mib"], 2) if cg_idx["peak_rss_mib"] else None,
            "index_proc_peaks_mib": cg_idx.get("proc_peaks_mib", {}),
            "disk_mib": cg_disk,
            "queries": cg_queries,
            "branch_freshness_without_reindex": {
                "found_new_caller": "BenchFreshnessBranchCallSite" in cg_fresh["stdout"],
                "elapsed_ms": round(cg_fresh["elapsed_s"] * 1000.0, 2),
                "drift_false_proven": False,
            },
        }

    # ---- 3. CodeDB (justrach/codedb) ----
    if "codedb" in selected_set:
        cdb_bin = bins["codedb"]
        cdb_home = c_root / "home_codedb"
        cdb_home.mkdir()
        cdb_env = os.environ.copy()
        cdb_env["HOME"] = str(cdb_home)
        cdb_env["CODEDB_NO_TELEMETRY"] = "1"
        try:
            cdb_idx = run_timed([cdb_bin, str(repo_cdb), "reindex", "--no-telemetry"], env=cdb_env, track_proc_peaks=True)
            cdb_disk = dir_size_mib(cdb_home / ".codedb")
            cdb_queries = {
                "symbol": bench_query([cdb_bin, str(repo_cdb), "symbol", sym, "--no-telemetry"], env=cdb_env, iters=iters),
                "callers": bench_query([cdb_bin, str(repo_cdb), "callers", sym, "--no-telemetry"], env=cdb_env, iters=iters),
                "impact_or_explain": bench_query([cdb_bin, str(repo_cdb), "explain", sym, "--no-telemetry"], env=cdb_env, iters=iters),
                "callpath": bench_query([cdb_bin, str(repo_cdb), "callpath", path_from, path_to, "--no-telemetry"], env=cdb_env, iters=iters),
                "search": bench_query([cdb_bin, str(repo_cdb), "search", phrase, "--no-telemetry"], env=cdb_env, iters=iters),
            }
            add_unindexed_branch_commit(repo_cdb, fresh_rel, fresh_pkg, sym)
            cdb_fresh = run_timed([cdb_bin, str(repo_cdb), "callers", sym, "--no-telemetry"], env=cdb_env)
            out["tools"]["codedb"] = {
                "index_ok": cdb_idx["returncode"] == 0,
                "cold_index_s": round(cdb_idx["elapsed_s"], 3),
                "index_peak_rss_mib": round(cdb_idx["peak_rss_mib"], 2) if cdb_idx["peak_rss_mib"] else None,
                "index_proc_peaks_mib": cdb_idx.get("proc_peaks_mib", {}),
                "disk_mib": cdb_disk,
                "queries": cdb_queries,
                "branch_freshness_without_reindex": {
                    "found_new_caller": "BenchFreshnessBranchCallSite" in cdb_fresh["stdout"],
                    "elapsed_ms": round(cdb_fresh["elapsed_s"] * 1000.0, 2),
                    "drift_false_proven": False,
                },
            }
        finally:
            stop_codedb_daemon(cdb_bin, cdb_env)

    # ---- 4. XERJ (xerj-org/xerj, lexical mode, no AST call graph) ----
    xerj_bin = bins.get("xerj")
    if "xerj" in selected_set and xerj_bin:
        xerj_data = c_root / "data_xerj"
        xerj_data.mkdir()
        xerj_env = os.environ.copy()
        xerj_env["XERJ_DISABLE_FEEDBACK"] = "true"
        xerj_env["XERJ_NO_AUTOSTART"] = "1"
        port = 19210 if name == "treedb-repo-mcp" else 19211
        url = f"http://127.0.0.1:{port}"
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            if probe.connect_ex(("127.0.0.1", port)) == 0:
                raise RuntimeError(f"port {port} is already in use; refusing to benchmark an existing XERJ instance")
        srv_err_path = c_root / "xerj_srv.stderr"
        srv_err_fh = open(srv_err_path, "w", encoding="utf-8")
        xerj_proc = subprocess.Popen(
            [
                xerj_bin,
                "--insecure",
                "--port",
                str(port),
                "-d",
                str(xerj_data),
                "--embed-mode",
                "lexical",
                "--disable-feedback",
            ],
            env=xerj_env,
            stdout=subprocess.DEVNULL,
            stderr=srv_err_fh,
            start_new_session=True,
        )
        try:
            if not wait_for_http("127.0.0.1", port, timeout_s=20.0):
                raise RuntimeError(f"xerj node failed to start on {url}")
            if xerj_proc.poll() is not None:
                raise RuntimeError(f"xerj node exited during startup with code {xerj_proc.returncode}")
            idx_err_path = c_root / "xerj_idx.stderr"
            with open(idx_err_path, "w", encoding="utf-8") as idx_err_fh:
                idx_p = subprocess.Popen(
                    [
                        "/usr/bin/time",
                        "-v",
                        xerj_bin,
                        "autoindex",
                        str(repo_xerj),
                        "--url",
                        url,
                        "--prefix",
                        "ax",
                        "--yes",
                        "--disable-feedback",
                    ],
                    env=xerj_env,
                    stdout=subprocess.DEVNULL,
                    stderr=idx_err_fh,
                    start_new_session=True,
                )
                t0 = time.perf_counter()
                idx_deadline = t0 + 1800
                srv_peaks = {"VmHWM": 0.0, "VmRSS": 0.0, "RssAnon": 0.0, "RssFile": 0.0}
                while idx_p.poll() is None:
                    if time.perf_counter() > idx_deadline:
                        for cp in reversed(find_descendants(idx_p.pid)):
                            try:
                                os.kill(cp, signal.SIGKILL)
                            except OSError:
                                pass
                        try:
                            os.killpg(os.getpgid(idx_p.pid), signal.SIGKILL)
                        except OSError:
                            pass
                        try:
                            idx_p.wait(timeout=5)
                        except subprocess.TimeoutExpired:
                            pass
                        raise subprocess.TimeoutExpired(["xerj", "autoindex"], 1800)
                    st = read_proc_rss_mib(xerj_proc.pid)
                    for k in srv_peaks:
                        if st.get(k, 0.0) > srv_peaks[k]:
                            srv_peaks[k] = st[k]
                    time.sleep(0.05)
                xerj_idx_s = time.perf_counter() - t0
            idx_err = idx_err_path.read_text(encoding="utf-8", errors="ignore")
            m = MAX_RSS_RE.search(idx_err)
            cli_rss = round(int(m.group(1)) / 1024.0, 2) if m else 0.0
            st_end = read_proc_rss_mib(xerj_proc.pid)
            for k in srv_peaks:
                if st_end.get(k, 0.0) > srv_peaks[k]:
                    srv_peaks[k] = st_end[k]
            xerj_disk = dir_size_mib(xerj_data)
            xerj_daemon_rss = read_proc_rss_mib(xerj_proc.pid)
            na_entry = {"ok": False, "na": True, "reason": "no AST call graph", "p50_ms": None, "p95_ms": None}
            xerj_cli_queries = {
                "symbol": bench_query([xerj_bin, "def", "--url", url, "--prefix", "ax", "--json", sym], env=xerj_env, iters=iters),
                "callers": dict(na_entry, peak_rss_mib=None),
                "impact_or_explain": dict(na_entry, peak_rss_mib=None),
                "callpath": dict(na_entry, peak_rss_mib=None),
                "search": bench_query([xerj_bin, "search", "--url", url, "--prefix", "ax", "--json", phrase], env=xerj_env, iters=iters),
            }
            xerj_rpc_queries = {
                "symbol": bench_http_rpc(
                    "127.0.0.1",
                    port,
                    "/ax-*/_search?request_cache=false",
                    {"size": 10, "_source": ["path", "name", "kind", "start_line"], "query": {"match": {"name": sym}}},
                    iters=iters,
                ),
                "callers": dict(na_entry),
                "impact_or_explain": dict(na_entry),
                "callpath": dict(na_entry),
                "search": bench_http_rpc(
                    "127.0.0.1",
                    port,
                    "/ax-*/_search?request_cache=false",
                    {"size": 10, "_source": False, "fields": ["_passage"], "query": {"query_string": {"query": f"\"{phrase}\""}}},
                    iters=iters,
                ),
            }
            add_unindexed_branch_commit(repo_xerj, fresh_rel, fresh_pkg, sym)
            x_fresh = run_timed([xerj_bin, "search", "--url", url, "--prefix", "ax", "--json", "BenchFreshnessBranchCallSite"], env=xerj_env)
            combined_peak = round(srv_peaks["VmHWM"] + cli_rss, 2)
            xerj_fresh_obj = {
                "found_new_caller": Path(fresh_rel).name in x_fresh["stdout"],
                "elapsed_ms": round(x_fresh["elapsed_s"] * 1000.0, 2),
                "drift_false_proven": False,
            }
            out["tools"]["xerj"] = {
                "index_ok": idx_p.returncode == 0,
                "cold_index_s": round(xerj_idx_s, 3),
                "index_peak_rss_mib": combined_peak,
                "index_server_peaks_mib": {k: round(v, 2) for k, v in srv_peaks.items()},
                "index_client_ru_maxrss_mib": cli_rss,
                "disk_mib": xerj_disk,
                "daemon_rss_mib": xerj_daemon_rss,
                "queries": xerj_cli_queries,
                "branch_freshness_without_reindex": xerj_fresh_obj,
            }
            out["tools"]["xerj_warm_rpc"] = {
                "index_ok": idx_p.returncode == 0,
                "cold_index_s": round(xerj_idx_s, 3),
                "index_peak_rss_mib": combined_peak,
                "index_server_peaks_mib": {k: round(v, 2) for k, v in srv_peaks.items()},
                "index_client_ru_maxrss_mib": cli_rss,
                "disk_mib": xerj_disk,
                "daemon_rss_mib": xerj_daemon_rss,
                "queries": strip_internal_keys(xerj_rpc_queries),
                "branch_freshness_without_reindex": xerj_fresh_obj,
            }
        finally:
            try:
                os.killpg(os.getpgid(xerj_proc.pid), signal.SIGTERM)
            except OSError:
                xerj_proc.terminate()
            try:
                xerj_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(os.getpgid(xerj_proc.pid), signal.SIGKILL)
                except OSError:
                    xerj_proc.kill()
                xerj_proc.wait()
            srv_err_fh.close()

    # ---- 5. codebase-memory-mcp (DeusData/codebase-memory-mcp, C + SQLite WAL) ----
    cbm_bin = bins.get("codebase_memory")
    if "codebase_memory" in selected_set and cbm_bin:
        cbm_cache = c_root / "cbm_cache"
        cbm_cache.mkdir(mode=0o700)
        cbm_env = os.environ.copy()
        cbm_env["CBM_CACHE_DIR"] = str(cbm_cache)
        proj_name = name
        cypher_callpath = (
            f"MATCH (a {{name: '{path_from}'}})-[:CALLS*1..5]->(b {{name: '{path_to}'}}) "
            f"RETURN a.name, b.name LIMIT 10"
        )
        cbm_tool_specs = {
            "symbol": ("search_graph", {"project": proj_name, "name_pattern": sym, "limit": 10}),
            "callers": ("trace_path", {"project": proj_name, "function_name": sym, "direction": "inbound", "depth": 1, "limit": 25}),
            "impact_or_explain": ("trace_path", {"project": proj_name, "function_name": sym, "direction": "inbound", "depth": 2, "limit": 25}),
            "callpath": ("query_graph", {"project": proj_name, "query": cypher_callpath}),
            "search": ("search_code", {"project": proj_name, "pattern": phrase, "limit": 10}),
        }
        stop_cbm_daemon(cbm_bin, cbm_env)
        try:
            cbm_idx = run_timed_scoped(
                [cbm_bin, "cli", "--quiet", "--json", "index_repository", json.dumps({"repo_path": str(repo_cbm), "name": proj_name})],
                env=cbm_env,
                timeout=1800,
            )
            cbm_disk = dir_size_mib(cbm_cache)

            # Start warm persistent MCP stdio JSON-RPC server first so BOTH MCP RPC and warm CLI
            # queries hit the warm daemon (apples-to-apples with treedb_warm_cli / codedb).
            mcp_unit = f"bench-cbm-srv-{uuid.uuid4().hex[:10]}.scope"
            mcp_cmd = (
                ["systemd-run", "--user", "--scope", "--quiet", "--unit", mcp_unit, "--", cbm_bin]
                if shutil.which("systemd-run")
                else [cbm_bin]
            )
            mcp_client = MCPStdioClient(mcp_cmd, env=cbm_env)
            cbm_mcp_queries = {}
            cbm_cli_queries = {}
            cbm_daemon_rss = {}
            cbm_mcp_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
            cbm_cli_fresh = {"stdout": "", "elapsed_s": 0.0}
            try:
                mcp_client.initialize()
                cbm_mcp_queries = {
                    qname: bench_mcp_stdio(mcp_client, tname, targs, iters=iters)
                    for qname, (tname, targs) in cbm_tool_specs.items()
                }
                cbm_cli_queries = {
                    qname: bench_query(
                        [cbm_bin, "cli", "--quiet", "--json", tname, json.dumps(targs)],
                        env=cbm_env,
                        iters=iters,
                    )
                    for qname, (tname, targs) in cbm_tool_specs.items()
                }
                # Capture peak RSS across all PIDs in the MCP scope (including detached worker daemon)
                d_pids = set([mcp_client.proc.pid] + find_descendants(mcp_client.proc.pid))
                for dp in list(d_pids):
                    d_pids.update(read_cgroup_procs(dp))
                for dp in d_pids:
                    st = read_proc_rss_mib(dp)
                    if st.get("VmRSS", 0) > cbm_daemon_rss.get("VmRSS", 0):
                        cbm_daemon_rss = st

                # Unindexed branch freshness test (without calling index_repository again)
                add_unindexed_branch_commit(repo_cbm, fresh_rel, fresh_pkg, sym)
                f_mcp = bench_mcp_stdio(
                    mcp_client,
                    "trace_path",
                    {"project": proj_name, "function_name": sym, "direction": "inbound", "depth": 1, "limit": 25},
                    warmup=0,
                    iters=1,
                )
                cbm_mcp_fresh = {
                    "found_new_caller": "BenchFreshnessBranchCallSite" in f_mcp.get("_last_stdout", ""),
                    "elapsed_ms": f_mcp.get("p50_ms"),
                    "drift_false_proven": False,
                }
                cbm_cli_fresh = run_timed(
                    [cbm_bin, "cli", "--quiet", "--json", "trace_path", json.dumps({"project": proj_name, "function_name": sym, "direction": "inbound", "depth": 1, "limit": 25})],
                    env=cbm_env,
                )
            finally:
                mcp_client.close()
                if shutil.which("systemd-run"):
                    try:
                        subprocess.run(["systemctl", "--user", "stop", mcp_unit], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
                    except Exception:
                        pass

            out["tools"]["codebase_memory"] = {
                "index_ok": cbm_idx["returncode"] == 0,
                "cold_index_s": round(cbm_idx["elapsed_s"], 3),
                "index_peak_rss_mib": round(cbm_idx["peak_rss_mib"], 2) if cbm_idx["peak_rss_mib"] else None,
                "cgroup_peak_mib": cbm_idx.get("cgroup_peak_mib"),
                "index_proc_peaks_mib": cbm_idx.get("proc_peaks_mib", {}),
                "disk_mib": cbm_disk,
                "daemon_rss_mib": cbm_daemon_rss,
                "queries": cbm_cli_queries,
                "branch_freshness_without_reindex": {
                    "found_new_caller": "BenchFreshnessBranchCallSite" in cbm_cli_fresh["stdout"],
                    "elapsed_ms": round(cbm_cli_fresh["elapsed_s"] * 1000.0, 2),
                    "drift_false_proven": False,
                },
            }
            out["tools"]["codebase_memory_mcp_rpc"] = {
                "index_ok": cbm_idx["returncode"] == 0,
                "cold_index_s": round(cbm_idx["elapsed_s"], 3),
                "index_peak_rss_mib": round(cbm_idx["peak_rss_mib"], 2) if cbm_idx["peak_rss_mib"] else None,
                "cgroup_peak_mib": cbm_idx.get("cgroup_peak_mib"),
                "index_proc_peaks_mib": cbm_idx.get("proc_peaks_mib", {}),
                "disk_mib": cbm_disk,
                "daemon_rss_mib": cbm_daemon_rss,
                "queries": strip_internal_keys(cbm_mcp_queries),
                "branch_freshness_without_reindex": cbm_mcp_fresh,
            }
        finally:
            stop_cbm_daemon(cbm_bin, cbm_env)

    return out


def parse_engines(raw: str, bins: dict) -> list:
    if not raw or raw.strip().lower() == "all":
        return [e for e in VALID_ENGINES if bins.get(e)]
    engines = [e.strip() for e in raw.split(",") if e.strip()]
    unknown = [e for e in engines if e not in VALID_ENGINES]
    if unknown:
        raise ValueError(f"Unknown engines: {unknown}. Valid: {VALID_ENGINES}")
    return engines


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--treedb-bin", default="")
    ap.add_argument("--treedb-cli-bin", default="")
    ap.add_argument("--codegraph-bin", default="")
    ap.add_argument("--codedb-bin", default="")
    ap.add_argument("--xerj-bin", default="")
    ap.add_argument("--codebase-memory-bin", default="")
    ap.add_argument("--engines", default="all", help=f"Comma-separated engines ({','.join(VALID_ENGINES)}) or 'all'")
    ap.add_argument("--corpora", default="all", help="Comma-separated corpus names (treedb-repo-mcp,gomap) or 'all'")
    ap.add_argument("--merge-into", default="", help="Existing results.json to preserve unselected engines and merge into")
    ap.add_argument("--work-dir", default="/tmp/bench_vs_cg_cdb/work")
    ap.add_argument("--out", default="/tmp/bench_vs_cg_cdb/results.json")
    ap.add_argument("--iters", type=int, default=15)
    ap.add_argument("--repo-mcp-src", default="/mnt/fast4tb/treedb-mcp/mirrors/snissn__treedb-repo-mcp")
    ap.add_argument("--gomap-src", default="/mnt/fast4tb/treedb-mcp/mirrors/snissn__gomap")
    args = ap.parse_args()

    bins = {
        "treedb": args.treedb_bin or None,
        "treedb_cli": args.treedb_cli_bin or None,
        "codegraph": args.codegraph_bin or None,
        "codedb": args.codedb_bin or None,
        "xerj": args.xerj_bin or None,
        "codebase_memory": args.codebase_memory_bin or None,
    }
    selected_engines = parse_engines(args.engines, bins)
    if not selected_engines:
        raise SystemExit("No engines selected (provide --engines and corresponding --*-bin flags).")
    for eng in selected_engines:
        if not bins.get(eng):
            raise SystemExit(f"Engine '{eng}' selected in --engines, but its binary flag was not provided.")

    existing = None
    pinned_shas = {}
    if args.merge_into:
        merge_path = Path(args.merge_into)
        existing = json.loads(merge_path.read_text(encoding="utf-8"))
        for c in existing.get("corpora", []):
            cname = c.get("corpus", {}).get("name")
            sha = c.get("corpus", {}).get("head_sha")
            if cname and sha:
                pinned_shas[cname] = sha

    all_corpora = [
        {
            "name": "treedb-repo-mcp",
            "src": args.repo_mcp_src,
            "symbol": "SearchSymbols",
            "callpath_from": "SearchUnified",
            "callpath_to": "SearchCode",
            "phrase": "commit-pinned ref failed closed",
            "fresh_file": "internal/search/bench_freshness_tmp.go",
            "fresh_pkg": "search",
        },
        {
            "name": "gomap",
            "src": args.gomap_src,
            "symbol": "InsertBatch",
            "callpath_from": "Open",
            "callpath_to": "Checkpoint",
            "phrase": "IndexOuterLeavesInValueLog",
            "fresh_file": "TreeDB/collections/bench_freshness_tmp.go",
            "fresh_pkg": "collections",
        },
    ]
    if args.corpora and args.corpora.strip().lower() != "all":
        want_c = {c.strip() for c in args.corpora.split(",") if c.strip()}
        corpora = [c for c in all_corpora if c["name"] in want_c]
    else:
        corpora = all_corpora

    versions = {}
    if "treedb" in selected_engines:
        versions["treedb"] = subprocess.check_output([bins["treedb"], "version"], text=True).strip()
    if "codegraph" in selected_engines:
        versions["codegraph"] = subprocess.check_output([bins["codegraph"], "--version"], text=True).strip()
    if "codedb" in selected_engines:
        versions["codedb"] = subprocess.check_output([bins["codedb"], "--version"], text=True).strip()
    if "xerj" in selected_engines:
        versions["xerj"] = subprocess.check_output([bins["xerj"], "--version"], text=True).strip()
    if "codebase_memory" in selected_engines:
        versions["codebase_memory"] = subprocess.check_output([bins["codebase_memory"], "--version"], text=True).strip()

    results = {
        "host": {
            "hostname": platform.node(),
            "platform": platform.platform(),
            "cpu_count": os.cpu_count(),
            "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        },
        "versions": versions,
        "iters": args.iters,
        "corpora": [],
    }

    work_root = Path(args.work_dir)
    work_root.mkdir(parents=True, exist_ok=True)
    for c in corpora:
        sha = pinned_shas.get(c["name"], "")
        print(f"=== Running corpus: {c['name']} (engines={selected_engines}, pinned_sha={sha or 'HEAD'}) ===", flush=True)
        res = run_corpus(c, bins, work_root, args.iters, selected_engines=selected_engines, pinned_sha=sha)
        results["corpora"].append(res)

    final_results = merge_compare_results(existing, results, selected_engines) if existing is not None else results
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(final_results, indent=2) + "\n", encoding="utf-8")
    print(f"Wrote {out_path}", flush=True)


if __name__ == "__main__":
    main()
