#!/usr/bin/env python3
"""
Two-Tier No-Swap Memory Survival Benchmark (4 GiB Laptop Cap + 24 GiB Workstation Cap):
  Pure-TreeDB treedb-repo-mcp (zero sidecars)
  vs. CodeGraph (v1.6.7)
  vs. CodeDB (v0.2.5864)
  vs. XERJ (v1.0.0-rc.105, lexical mode, no AST call graph)
  vs. codebase-memory-mcp (DeusData/codebase-memory-mcp, C + SQLite WAL)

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
MAX_RSS_RE = re.compile(r"Maximum resident set size \(kbytes\):\s*(\d+)")


def parse_mem_limit_mb(mem_limit: str) -> int:
    s = mem_limit.strip().upper()
    if s.endswith("G"):
        return int(float(s[:-1]) * 1024)
    if s.endswith("M"):
        return int(float(s[:-1]))
    return int(s)


def cgroup_wrap(cmd, mem_limit: str, unit_name: str = ""):
    prefix = [
        "systemd-run",
        "--user",
        "--scope",
        "--quiet",
    ]
    if unit_name:
        prefix += ["--unit", f"{unit_name}.scope"]
    return prefix + [
        "-p",
        f"MemoryMax={mem_limit}",
        "-p",
        "MemorySwapMax=0",
        "--",
    ] + cmd


def stop_scope_unit(unit_name: str):
    if not unit_name:
        return
    scope = f"{unit_name}.scope"
    for action in (["kill", "-s", "SIGKILL", scope], ["stop", scope]):
        try:
            subprocess.run(
                ["systemctl", "--user"] + action,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=5,
            )
        except Exception:
            pass


def detect_oom(returncode: int, stderr: str, oom_kills=None) -> bool:
    if oom_kills is not None and oom_kills > 0:
        return True
    if returncode in (137, -9):
        return True
    low = (stderr or "").lower()
    return (
        "out of memory" in low
        or "cannot allocate memory" in low
    )


def read_cgroup_oom_kill_count(pid: int):
    try:
        with open(f"/proc/{pid}/cgroup", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("0::"):
                    rel = line.strip()[3:]
                    p = f"/sys/fs/cgroup{rel}/memory.events"
                    if os.path.exists(p):
                        for ev in Path(p).read_text().splitlines():
                            if ev.startswith("oom_kill "):
                                return int(ev.split()[1])
    except OSError:
        pass
    return None


def read_proc_rss_mib(pid: int) -> dict:
    out = {}
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("VmRSS:"):
                    out["vm_rss_mib"] = round(int(line.split()[1]) / 1024.0, 2)
                elif line.startswith("VmHWM:"):
                    out["vm_hwm_mib"] = round(int(line.split()[1]) / 1024.0, 2)
                elif line.startswith("RssAnon:"):
                    out["rss_anon_mib"] = round(int(line.split()[1]) / 1024.0, 2)
                elif line.startswith("RssFile:"):
                    out["rss_file_mib"] = round(int(line.split()[1]) / 1024.0, 2)
    except OSError:
        pass
    return out


def read_cgroup_peak_mib(pid: int):
    try:
        with open(f"/proc/{pid}/cgroup", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("0::"):
                    rel = line.strip()[3:]
                    p = f"/sys/fs/cgroup{rel}/memory.peak"
                    if os.path.exists(p):
                        return round(int(Path(p).read_text().strip()) / (1024.0 * 1024.0), 2)
    except OSError:
        pass
    return None


def read_cgroup_procs(pid: int):
    out = []
    try:
        with open(f"/proc/{pid}/cgroup", "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("0::"):
                    rel = line.strip()[3:]
                    p = f"/sys/fs/cgroup{rel}/cgroup.procs"
                    if os.path.exists(p):
                        for l in Path(p).read_text().splitlines():
                            s = l.strip()
                            if s.isdigit():
                                out.append(int(s))
    except OSError:
        pass
    return out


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


def run_timed_capped(cmd, mem_limit: str, cwd=None, env=None, timeout=1800, poll_proc=True):
    unit_name = f"bench-surv-{uuid.uuid4().hex[:10]}"
    full_cmd = cgroup_wrap(["/usr/bin/time", "-v"] + cmd, mem_limit, unit_name=unit_name)
    t0 = time.perf_counter()
    if not poll_proc:
        try:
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
            rss_mib = round(int(m.group(1)) / 1024.0, 2) if m else None
            return {
                "returncode": proc.returncode,
                "timed_out": False,
                "oom_killed": detect_oom(proc.returncode, proc.stderr),
                "elapsed_s": elapsed_s,
                "peak_rss_mib": rss_mib,
                "stdout": proc.stdout,
                "stderr": proc.stderr,
            }
        except subprocess.TimeoutExpired as exc:
            stop_scope_unit(unit_name)
            elapsed_s = time.perf_counter() - t0
            return {
                "returncode": 124,
                "timed_out": True,
                "oom_killed": False,
                "elapsed_s": round(elapsed_s, 3),
                "peak_rss_mib": None,
                "stdout": (exc.stdout or "") if isinstance(exc.stdout, str) else "",
                "stderr": f"timeout after {timeout}s",
            }
        finally:
            stop_scope_unit(unit_name)

    oom_kills_seen = None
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
        peaks = {"vm_hwm_mib": 0.0, "vm_rss_mib": 0.0, "rss_anon_mib": 0.0, "rss_file_mib": 0.0}
        cg_peak = 0.0
        deadline = t0 + timeout
        timed_out = False
        try:
            while p.poll() is None:
                if time.perf_counter() > deadline:
                    timed_out = True
                    stop_scope_unit(unit_name)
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
                    break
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
                    okc = read_cgroup_oom_kill_count(cp)
                    if okc is not None:
                        oom_kills_seen = max(oom_kills_seen or 0, okc)
                time.sleep(0.2)
            try:
                p.wait(timeout=5)
            except subprocess.TimeoutExpired:
                stop_scope_unit(unit_name)
                try:
                    p.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    pass
        finally:
            stop_scope_unit(unit_name)
        elapsed_s = time.perf_counter() - t0
        out_f.seek(0)
        err_f.seek(0)
        stdout = out_f.read()
        stderr = err_f.read()
    if timed_out:
        return {
            "returncode": 124,
            "timed_out": True,
            "oom_killed": False,
            "elapsed_s": round(elapsed_s, 3),
            "peak_rss_mib": None,
            "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
            "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
            "stdout": stdout,
            "stderr": f"timeout after {timeout}s",
        }
    m = MAX_RSS_RE.search(stderr)
    rss_mib = round(int(m.group(1)) / 1024.0, 2) if m else None
    return {
        "returncode": p.returncode,
        "timed_out": False,
        "oom_killed": detect_oom(p.returncode, stderr, oom_kills=oom_kills_seen),
        "elapsed_s": round(elapsed_s, 3),
        "peak_rss_mib": rss_mib,
        "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
        "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
        "stdout": stdout,
        "stderr": stderr,
    }


def run_timed_direct(cmd, cwd=None, env=None, timeout=120):
    full_cmd = ["/usr/bin/time", "-v"] + cmd
    t0 = time.perf_counter()
    p = subprocess.Popen(
        full_cmd,
        cwd=cwd,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        start_new_session=True,
    )
    try:
        stdout, stderr = p.communicate(timeout=timeout)
        elapsed_s = time.perf_counter() - t0
        m = MAX_RSS_RE.search(stderr)
        rss_mib = round(int(m.group(1)) / 1024.0, 2) if m else None
        return {
            "returncode": p.returncode,
            "timed_out": False,
            "oom_killed": detect_oom(p.returncode, stderr),
            "elapsed_s": elapsed_s,
            "peak_rss_mib": rss_mib,
            "stdout": stdout,
            "stderr": stderr,
        }
    except subprocess.TimeoutExpired:
        try:
            os.killpg(os.getpgid(p.pid), signal.SIGKILL)
        except OSError:
            p.kill()
        try:
            p.wait(timeout=5)
        except subprocess.TimeoutExpired:
            pass
        return {
            "returncode": 124,
            "timed_out": True,
            "oom_killed": False,
            "elapsed_s": round(time.perf_counter() - t0, 3),
            "peak_rss_mib": None,
            "stdout": "",
            "stderr": f"timeout after {timeout}s",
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


def wait_for_socket(sock_path: str, timeout_s: float = 30.0) -> bool:
    deadline = time.perf_counter() + timeout_s
    while time.perf_counter() < deadline:
        if os.path.exists(sock_path):
            try:
                s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                s.settimeout(1.0)
                s.connect(sock_path)
                s.close()
                return True
            except OSError:
                pass
        time.sleep(0.05)
    return False


def wait_for_http(host: str, port: int, timeout_s: float = 30.0) -> bool:
    deadline = time.perf_counter() + timeout_s
    while time.perf_counter() < deadline:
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


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, sock_path: str, timeout: int = 60):
        super().__init__("localhost", timeout=timeout)
        self.sock_path = sock_path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(self.timeout)
        s.connect(self.sock_path)
        self.sock = s


def bench_unix_rpc(sock_path: str, endpoint: str, payload: dict, warmup: int = 2, iters: int = 10):
    body = json.dumps(payload).encode("utf-8")
    conn = UnixHTTPConnection(sock_path, timeout=60)
    headers = {"Content-Type": "application/json"}
    last_resp = b""
    try:
        for _ in range(warmup):
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            if resp.status != 200:
                return {"ok": False, "status": resp.status, "error": last_resp.decode("utf-8", "ignore")[:300], "p50_ms": None, "p95_ms": None}
        times_ms = []
        for _ in range(iters):
            t0 = time.perf_counter()
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            elapsed_ms = (time.perf_counter() - t0) * 1000.0
            if resp.status != 200:
                return {"ok": False, "status": resp.status, "error": last_resp.decode("utf-8", "ignore")[:300], "p50_ms": None, "p95_ms": None}
            times_ms.append(elapsed_ms)
        return {
            "ok": True,
            "p50_ms": percentile(times_ms, 50),
            "p95_ms": percentile(times_ms, 95),
            "min_ms": round(min(times_ms), 2),
            "stdout_bytes": len(last_resp),
            "non_empty": len(last_resp.strip()) > 0,
            "_last_stdout": last_resp.decode("utf-8", "ignore"),
        }
    except Exception as exc:
        return {"ok": False, "error": str(exc)[:300], "p50_ms": None, "p95_ms": None}
    finally:
        conn.close()


def bench_http_rpc(host: str, port: int, endpoint: str, payload: dict, warmup: int = 2, iters: int = 10):
    body = json.dumps(payload).encode("utf-8")
    conn = http.client.HTTPConnection(host, port, timeout=60)
    headers = {"Content-Type": "application/json"}
    last_resp = b""
    try:
        for _ in range(warmup):
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            if resp.status != 200:
                return {"ok": False, "status": resp.status, "error": last_resp.decode("utf-8", "ignore")[:300], "p50_ms": None, "p95_ms": None}
        times_ms = []
        for _ in range(iters):
            t0 = time.perf_counter()
            conn.request("POST", endpoint, body=body, headers=headers)
            resp = conn.getresponse()
            last_resp = resp.read()
            elapsed_ms = (time.perf_counter() - t0) * 1000.0
            if resp.status != 200:
                return {"ok": False, "status": resp.status, "error": last_resp.decode("utf-8", "ignore")[:300], "p50_ms": None, "p95_ms": None}
            times_ms.append(elapsed_ms)
        return {
            "ok": True,
            "p50_ms": percentile(times_ms, 50),
            "p95_ms": percentile(times_ms, 95),
            "min_ms": round(min(times_ms), 2),
            "stdout_bytes": len(last_resp),
            "non_empty": len(last_resp.strip()) > 0,
            "_last_stdout": last_resp.decode("utf-8", "ignore"),
        }
    except Exception as exc:
        return {"ok": False, "error": str(exc)[:300], "p50_ms": None, "p95_ms": None}
    finally:
        conn.close()


def bench_query_runner(runner_fn, warmup: int = 2, iters: int = 10):
    last_stdout = ""
    for _ in range(warmup):
        r = runner_fn()
        if r["returncode"] != 0:
            return {
                "ok": False,
                "oom_killed": r["oom_killed"],
                "returncode": r["returncode"],
                "error": r["stderr"][-400:],
                "p50_ms": None,
                "p95_ms": None,
                "peak_rss_mib": r["peak_rss_mib"],
            }
        last_stdout = r["stdout"]

    times_ms = []
    rss_vals = []
    for _ in range(iters):
        r = runner_fn()
        if r["returncode"] != 0:
            return {
                "ok": False,
                "oom_killed": r["oom_killed"],
                "returncode": r["returncode"],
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
        "oom_killed": False,
        "p50_ms": percentile(times_ms, 50),
        "p95_ms": percentile(times_ms, 95),
        "min_ms": round(min(times_ms), 2),
        "peak_rss_mib": round(max(rss_vals), 2) if rss_vals else None,
        "stdout_bytes": len(last_stdout.encode("utf-8", errors="ignore")),
        "non_empty": len(last_stdout.strip()) > 0,
    }


def bench_query_capped(cmd, mem_limit: str, cwd=None, env=None, warmup: int = 2, iters: int = 10, timeout: int = 120):
    res = bench_query_runner(
        lambda: run_timed_capped(cmd, mem_limit, cwd=cwd, env=env, timeout=timeout, poll_proc=False),
        warmup=warmup,
        iters=iters,
    )
    res["timing_boundary"] = "includes_systemd_scope"
    return res


def bench_query_direct(cmd, cwd=None, env=None, warmup: int = 2, iters: int = 10, timeout: int = 120):
    return bench_query_runner(
        lambda: run_timed_direct(cmd, cwd=cwd, env=env, timeout=timeout),
        warmup=warmup,
        iters=iters,
    )


def git_clone_clean(src: str, dst: Path, checkout_sha: str = ""):
    if dst.exists():
        shutil.rmtree(dst)
    subprocess.run(["git", "clone", "-q", "--local", src, str(dst)], check=True)
    if checkout_sha:
        subprocess.run(["git", "-C", str(dst), "checkout", "-q", checkout_sha], check=True)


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
                "clientInfo": {"name": "treedb-survival-bench", "version": "1.0"},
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


def bench_mcp_stdio(client: MCPStdioClient, tool_name: str, arguments: dict, warmup: int = 2, iters: int = 10):
    last_text = ""
    try:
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
            "min_ms": round(min(times_ms), 2),
            "stdout_bytes": len(last_text.encode("utf-8", errors="ignore")),
            "non_empty": len(last_text.strip()) > 0,
            "_last_stdout": last_text,
        }
    except Exception as exc:
        return {"ok": False, "error": str(exc)[:400], "p50_ms": None, "p95_ms": None}


def run_cbm_under_cap(corpus_cfg: dict, cbm_bin: str, c_root: Path, mem_limit: str, iters: int, index_timeout: int, pinned_sha: str = ""):
    name = corpus_cfg["name"]
    sym = corpus_cfg["symbol"]
    path_from = corpus_cfg["callpath_from"]
    path_to = corpus_cfg["callpath_to"]
    phrase = corpus_cfg["phrase"]
    repo_cbm = c_root / "repo_cbm"
    cbm_cache = c_root / "cbm_cache"
    cbm_cache.mkdir(mode=0o700)
    git_clone_clean(corpus_cfg["src"], repo_cbm, checkout_sha=pinned_sha)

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
        cbm_idx = run_timed_capped(
            [cbm_bin, "cli", "--quiet", "--json", "index_repository", json.dumps({"repo_path": str(repo_cbm), "name": proj_name})],
            mem_limit=mem_limit,
            env=cbm_env,
            timeout=index_timeout,
        )
        cbm_disk = dir_size_mib(cbm_cache)
        print(
            f"[{mem_limit}][{name}]   codebase-memory-mcp index: rc={cbm_idx['returncode']} oom={cbm_idx['oom_killed']} "
            f"time={cbm_idx['elapsed_s']}s cg_peak={cbm_idx.get('cgroup_peak_mib')} MiB "
            f"proc={cbm_idx.get('proc_peaks_mib')} ru_maxrss={cbm_idx['peak_rss_mib']} MiB disk={cbm_disk} MiB",
            flush=True,
        )
        if cbm_idx["returncode"] != 0:
            return {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": cbm_idx["returncode"],
                "oom_killed": cbm_idx["oom_killed"],
                "timed_out": cbm_idx["timed_out"],
                "cold_index_s": cbm_idx["elapsed_s"],
                "index_peak_rss_mib": cbm_idx["peak_rss_mib"],
                "cgroup_peak_mib": cbm_idx.get("cgroup_peak_mib"),
                "proc_peaks_mib": cbm_idx.get("proc_peaks_mib", {}),
                "disk_mib": cbm_disk,
                "error": cbm_idx["stderr"][-500:],
            }

        # Indexing survived cap; measure warm MCP stdio server INSIDE the cgroup cap + CLI queries + freshness.
        mcp_unit = f"bench-cbm-{uuid.uuid4().hex[:10]}"
        mcp_cmd = cgroup_wrap([cbm_bin], mem_limit=mem_limit, unit_name=mcp_unit)
        mcp_client = MCPStdioClient(mcp_cmd, env=cbm_env)
        mcp_queries = {}
        cli_queries = {}
        daemon_rss = {}
        mcp_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
        mcp_ok = True
        try:
            mcp_client.initialize()
            mcp_queries = {
                qname: bench_mcp_stdio(mcp_client, tname, targs, iters=iters)
                for qname, (tname, targs) in cbm_tool_specs.items()
            }
            cli_queries = {
                qname: bench_query_direct(
                    [cbm_bin, "cli", "--quiet", "--json", tname, json.dumps(targs)],
                    env=cbm_env,
                    iters=iters,
                )
                for qname, (tname, targs) in cbm_tool_specs.items()
            }
            d_pids = set([mcp_client.proc.pid] + find_descendants(mcp_client.proc.pid))
            for dp in list(d_pids):
                d_pids.update(read_cgroup_procs(dp))
            for dp in d_pids:
                st = read_proc_rss_mib(dp)
                if st.get("vm_rss_mib", 0) > daemon_rss.get("vm_rss_mib", 0):
                    daemon_rss = st
            fn1 = add_unindexed_branch_commit(repo_cbm, corpus_cfg, suffix=1)
            f_mcp = bench_mcp_stdio(
                mcp_client,
                "trace_path",
                {"project": proj_name, "function_name": sym, "direction": "inbound", "depth": 1, "limit": 25},
                warmup=0,
                iters=1,
            )
            mcp_fresh = {
                "found_new_caller": fn1 in f_mcp.get("_last_stdout", ""),
                "elapsed_ms": f_mcp.get("p50_ms"),
                "drift_false_proven": False,
            }
            if mcp_client.proc.poll() is not None:
                mcp_ok = False
        except Exception as exc:
            mcp_ok = False
            mcp_fresh["error"] = str(exc)[:300]
        finally:
            mcp_client.close()
            stop_scope_unit(mcp_unit)

        any_oom = any(q.get("oom_killed") for q in cli_queries.values())
        all_ok = mcp_ok and all(q.get("ok") for q in mcp_queries.values()) and all(q.get("ok") for q in cli_queries.values())
        return {
            "survived_cap": (not any_oom) and all_ok,
            "oom_killed": any_oom,
            "cold_index_s": cbm_idx["elapsed_s"],
            "index_peak_rss_mib": cbm_idx["peak_rss_mib"],
            "cgroup_peak_mib": cbm_idx.get("cgroup_peak_mib"),
            "proc_peaks_mib": cbm_idx.get("proc_peaks_mib", {}),
            "disk_mib": cbm_disk,
            "daemon_rss_mib": daemon_rss,
            "queries_mcp_rpc": strip_internal(mcp_queries),
            "queries_cli": cli_queries,
            "branch_freshness_without_reindex": mcp_fresh,
        }
    finally:
        stop_cbm_daemon(cbm_bin, cbm_env)
        shutil.rmtree(repo_cbm, ignore_errors=True)
        shutil.rmtree(cbm_cache, ignore_errors=True)


def merge_survival_results(existing: dict, new_results: dict, selected_engines: list) -> dict:
    merged = copy.deepcopy(existing)
    merged.setdefault("versions", {})
    for eng in selected_engines:
        if eng in new_results.get("versions", {}):
            merged["versions"][eng] = new_results["versions"][eng]
    merged["last_merged_engines"] = list(selected_engines)
    merged["last_merged_utc"] = new_results["host"]["timestamp_utc"]

    existing_tiers = {t["memory_max"]: t for t in merged.setdefault("tiers", [])}
    for new_t in new_results.get("tiers", []):
        mmax = new_t["memory_max"]
        if mmax not in existing_tiers:
            merged["tiers"].append(copy.deepcopy(new_t))
            existing_tiers[mmax] = merged["tiers"][-1]
        else:
            existing_corpora = {c["corpus"]["name"]: c for c in existing_tiers[mmax].setdefault("corpora", [])}
            for new_c in new_t.get("corpora", []):
                cname = new_c["corpus"]["name"]
                if cname not in existing_corpora:
                    existing_tiers[mmax]["corpora"].append(copy.deepcopy(new_c))
                    existing_corpora[cname] = existing_tiers[mmax]["corpora"][-1]
                else:
                    target_tools = existing_corpora[cname].setdefault("tools", {})
                    for tool_key, tool_val in new_c.get("tools", {}).items():
                        target_tools[tool_key] = copy.deepcopy(tool_val)
    return merged


def add_unindexed_branch_commit(repo_dir: Path, corpus_cfg: dict, suffix: int = 1):
    env = os.environ.copy()
    env.update(
        {
            "GIT_AUTHOR_NAME": "Bench",
            "GIT_AUTHOR_EMAIL": "bench@treedb.dev",
            "GIT_COMMITTER_NAME": "Bench",
            "GIT_COMMITTER_EMAIL": "bench@treedb.dev",
        }
    )
    if suffix == 1:
        subprocess.run(["git", "-C", str(repo_dir), "checkout", "-q", "-b", "bench-freshness"], check=True, env=env)
    rel = corpus_cfg["fresh_file"]
    lang = corpus_cfg["fresh_lang"]
    sym = corpus_cfg["symbol"]
    fn_name = "BenchFreshnessBranchCallSite" if suffix == 1 else f"BenchFreshnessBranchCallSite{suffix}"
    target = repo_dir / rel
    if lang == "go":
        pkg = corpus_cfg["fresh_pkg"]
        content = (
            f"package {pkg}\n\n"
            f"// {fn_name} is committed on a feature branch without re-indexing.\n"
            f"func {fn_name}() {{ _ = {sym}(nil, nil, 0, nil) }}\n"
        )
    else:
        content = (
            f"/* {fn_name} is committed on a feature branch without re-indexing. */\n"
            f"extern long {sym}(void *f, char *b, unsigned long c, void *p);\n"
            f"long {fn_name}(void) {{ return {sym}(0, 0, 0, 0); }}\n"
        )
    target.write_text(content, encoding="utf-8")
    subprocess.run(["git", "-C", str(repo_dir), "add", rel], check=True, env=env)
    subprocess.run(["git", "-C", str(repo_dir), "commit", "-q", "-m", f"bench: add unindexed branch caller {suffix}"], check=True, env=env)
    return fn_name


def stop_codedb_daemon(cdb_bin: str, cdb_env: dict, cdb_home: Path, repo_cdb: Path = None):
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
    for pat in [str(cdb_home)] + ([str(repo_cdb)] if repo_cdb is not None else []):
        try:
            subprocess.run(["pkill", "-f", pat], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
        except Exception:
            pass


def strip_internal(qmap: dict) -> dict:
    return {
        k: ({ik: iv for ik, iv in v.items() if not ik.startswith("_")} if isinstance(v, dict) else v)
        for k, v in qmap.items()
    }


def run_xerj_under_cap(corpus_cfg: dict, xerj_bin: str, c_root: Path, mem_limit: str, iters: int, index_timeout: int, port: int):
    name = corpus_cfg["name"]
    sym = corpus_cfg["symbol"]
    phrase = corpus_cfg["phrase"]
    repo_xerj = c_root / "repo_xerj"
    xerj_data = c_root / "data_xerj"
    xerj_data.mkdir()
    git_clone_clean(corpus_cfg["src"], repo_xerj)

    mem_mb = parse_mem_limit_mb(mem_limit)
    xerj_env = os.environ.copy()
    xerj_env["XERJ_DISABLE_FEEDBACK"] = "true"
    xerj_env["XERJ_NO_AUTOSTART"] = "1"
    xerj_env["XERJ_MAX_PROCESS_MEMORY_MB"] = str(mem_mb)

    url = f"http://127.0.0.1:{port}"
    # Run BOTH xerj server and xerj autoindex inside the SAME systemd-run cgroup scope.
    # The scope keeps the server alive after autoindex finishes until the parent signals
    # it via a sentinel file, so queries also run against the capped server.
    done_flag = c_root / "xerj_done.flag"
    idx_meta = c_root / "xerj_idx_meta.json"
    srv_err_log = c_root / "xerj_srv.stderr"
    time_log = c_root / "xerj_idx.time"
    scope_script = f"""
import json, os, re, subprocess, sys, time, http.client
url = {url!r}
port = {port}
xerj = {xerj_bin!r}
data = {str(xerj_data)!r}
repo = {str(repo_xerj)!r}
done_flag = {str(done_flag)!r}
idx_meta = {str(idx_meta)!r}
srv_err_log = {str(srv_err_log)!r}
time_log = {str(time_log)!r}
srv_err_fh = open(srv_err_log, "w", encoding="utf-8")
srv = subprocess.Popen(
    [xerj, "--insecure", "--port", str(port), "-d", data, "--embed-mode", "lexical", "--disable-feedback"],
    stdout=subprocess.DEVNULL, stderr=srv_err_fh
)
try:
    ready = False
    deadline = time.perf_counter() + 30.0
    while time.perf_counter() < deadline:
        if srv.poll() is not None:
            break
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=1.0)
            c.request("GET", "/")
            r = c.getresponse(); r.read(); c.close()
            if r.status < 500:
                ready = True
                break
        except Exception:
            pass
        time.sleep(0.1)
    if not ready:
        srv_err_fh.flush()
        srv_tail = open(srv_err_log, "r", encoding="utf-8", errors="replace").read()[-500:]
        meta = {{"rc": srv.returncode or 1, "oom": srv.returncode in (137, -9), "elapsed_s": 0.0, "stderr": srv_tail or "xerj server failed to start"}}
        open(idx_meta, "w").write(json.dumps(meta))
        sys.exit(meta["rc"])
    t0 = time.perf_counter()
    try:
        p = subprocess.run(
            ["/usr/bin/time", "-v", "-o", time_log, xerj, "autoindex", repo, "--url", url, "--prefix", "ax", "--yes", "--disable-feedback"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout={index_timeout}
        )
    except subprocess.TimeoutExpired:
        dt = time.perf_counter() - t0
        srv_err_fh.flush()
        srv_tail = open(srv_err_log, "r", encoding="utf-8", errors="replace").read()[-400:]
        meta = {{
            "rc": 124,
            "timed_out": True,
            "srv_alive": (srv.poll() is None),
            "srv_pid": srv.pid,
            "elapsed_s": round(dt, 3),
            "cli_ru_maxrss_mib": None,
            "stderr": ("timeout after {index_timeout}s" + ("\\n[server] " + srv_tail if srv_tail else "")).strip(),
        }}
        open(idx_meta, "w").write(json.dumps(meta))
        sys.exit(124)
    dt = time.perf_counter() - t0
    time_txt = open(time_log, "r", encoding="utf-8", errors="replace").read() if os.path.exists(time_log) else ""
    m = re.search(r"Maximum resident set size \\(kbytes\\):\\s*(\\d+)", time_txt)
    cli_rss = round(int(m.group(1)) / 1024.0, 2) if m else None
    srv_alive = (srv.poll() is None)
    srv_err_fh.flush()
    srv_tail = open(srv_err_log, "r", encoding="utf-8", errors="replace").read()[-400:]
    meta = {{
        "rc": p.returncode if srv_alive else (srv.returncode or 137),
        "srv_alive": srv_alive,
        "srv_pid": srv.pid,
        "elapsed_s": round(dt, 3),
        "cli_ru_maxrss_mib": cli_rss,
        "stderr": (p.stderr[-400:] + ("\\n[server] " + srv_tail if srv_tail else "")).strip(),
    }}
    open(idx_meta, "w").write(json.dumps(meta))
    if meta["rc"] == 0 and srv_alive:
        while not os.path.exists(done_flag) and srv.poll() is None:
            time.sleep(0.1)
    sys.exit(meta["rc"])
finally:
    srv_err_fh.close()
    if srv.poll() is None:
        srv.terminate()
        try:
            srv.wait(timeout=5)
        except Exception:
            srv.kill()
            srv.wait()
"""

    xerj_unit = f"bench-xerj-{uuid.uuid4().hex[:10]}"
    scope_cmd = cgroup_wrap(["python3", "-u", "-c", scope_script], mem_limit, unit_name=xerj_unit)
    t0 = time.perf_counter()
    sp = subprocess.Popen(scope_cmd, env=xerj_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    peaks = {"vm_hwm_mib": 0.0, "vm_rss_mib": 0.0, "rss_anon_mib": 0.0, "rss_file_mib": 0.0}
    cg_peak = 0.0
    oom_kills_seen = None
    deadline = t0 + index_timeout + 30
    timed_out = False
    try:
        while sp.poll() is None and not idx_meta.exists():
            if time.perf_counter() > deadline:
                timed_out = True
                stop_scope_unit(xerj_unit)
                sp.kill()
                break
            for cp in find_descendants(sp.pid):
                st = read_proc_rss_mib(cp)
                for k in peaks:
                    if st.get(k, 0.0) > peaks[k]:
                        peaks[k] = st[k]
                cg = read_cgroup_peak_mib(cp)
                if cg and cg > cg_peak:
                    cg_peak = cg
                okc = read_cgroup_oom_kill_count(cp)
                if okc is not None:
                    oom_kills_seen = max(oom_kills_seen or 0, okc)
            time.sleep(0.25)

        xerj_disk = dir_size_mib(xerj_data)
        if timed_out:
            return {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": 124,
                "oom_killed": False,
                "timed_out": True,
                "cold_index_s": round(time.perf_counter() - t0, 3),
                "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
                "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
                "disk_mib": xerj_disk,
            }

        if not idx_meta.exists():
            out, err = sp.communicate()
            oom = detect_oom(sp.returncode, err, oom_kills=oom_kills_seen)
            return {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": sp.returncode,
                "oom_killed": oom,
                "timed_out": False,
                "cold_index_s": round(time.perf_counter() - t0, 3),
                "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
                "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
                "disk_mib": xerj_disk,
                "error": err[-500:],
            }

        meta = json.loads(idx_meta.read_text(encoding="utf-8"))
        if meta["rc"] != 0 or not meta.get("srv_alive"):
            done_flag.write_text("stop")
            out, err = sp.communicate()
            is_timeout = bool(meta.get("timed_out"))
            oom = False if is_timeout else detect_oom(meta["rc"], meta.get("stderr", "") + err, oom_kills=oom_kills_seen)
            return {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": meta["rc"],
                "oom_killed": oom,
                "timed_out": is_timeout,
                "cold_index_s": meta.get("elapsed_s", round(time.perf_counter() - t0, 3)),
                "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
                "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
                "disk_mib": xerj_disk,
                "error": (meta.get("stderr", "") + err)[-500:],
            }

        # Indexing succeeded inside the cgroup cap; measure warm HTTP RPC (?request_cache=false) + CLI + freshness
        daemon_rss = read_proc_rss_mib(meta["srv_pid"])
        na_entry = {"ok": False, "na": True, "reason": "no AST call graph", "p50_ms": None, "p95_ms": None}
        rpc_queries = {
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
        cli_queries = {
            "symbol": bench_query_direct([xerj_bin, "def", "--url", url, "--prefix", "ax", "--json", sym], env=xerj_env, iters=iters),
            "callers": dict(na_entry, peak_rss_mib=None),
            "impact_or_explain": dict(na_entry, peak_rss_mib=None),
            "callpath": dict(na_entry, peak_rss_mib=None),
            "search": bench_query_direct([xerj_bin, "search", "--url", url, "--prefix", "ax", "--json", phrase], env=xerj_env, iters=iters),
        }
        fn1 = add_unindexed_branch_commit(repo_xerj, corpus_cfg, suffix=1)
        x_fresh = run_timed_direct([xerj_bin, "search", "--url", url, "--prefix", "ax", "--json", fn1], env=xerj_env)
        srv_still_alive = (sp.poll() is None)
        cg_final = read_cgroup_peak_mib(meta["srv_pid"])
        if cg_final and cg_final > cg_peak:
            cg_peak = cg_final
        oom_kills_final = read_cgroup_oom_kill_count(meta["srv_pid"])
        done_flag.write_text("stop")
        sp.wait(timeout=15)
        all_ok = (
            srv_still_alive
            and rpc_queries["symbol"].get("ok")
            and rpc_queries["search"].get("ok")
            and cli_queries["symbol"].get("ok")
            and cli_queries["search"].get("ok")
            and x_fresh["returncode"] == 0
        )
        return {
            "survived_cap": bool(all_ok),
            "oom_killed": bool(oom_kills_final and oom_kills_final > 0),
            "cold_index_s": meta["elapsed_s"],
            "cgroup_peak_mib": round(cg_peak, 2) if cg_peak > 0 else None,
            "proc_peaks_mib": {k: round(v, 2) for k, v in peaks.items() if v > 0},
            "index_client_ru_maxrss_mib": meta.get("cli_ru_maxrss_mib"),
            "disk_mib": xerj_disk,
            "daemon_rss_mib": daemon_rss,
            "queries_warm_rpc": strip_internal(rpc_queries),
            "queries_cli": cli_queries,
            "branch_freshness_without_reindex": {
                "found_new_caller": Path(corpus_cfg["fresh_file"]).name in x_fresh["stdout"],
                "elapsed_ms": round(x_fresh["elapsed_s"] * 1000.0, 2),
                "drift_false_proven": False,
            },
        }
    finally:
        try:
            done_flag.write_text("stop")
        except Exception:
            pass
        if sp.poll() is None:
            sp.terminate()
            try:
                sp.wait(timeout=5)
            except Exception:
                sp.kill()
                sp.wait()
        stop_scope_unit(xerj_unit)
        try:
            subprocess.run(["pkill", "-f", str(xerj_data)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
        except Exception:
            pass
        shutil.rmtree(repo_xerj, ignore_errors=True)
        shutil.rmtree(xerj_data, ignore_errors=True)


def run_corpus(corpus_cfg: dict, bins: dict, work_root: Path, mem_limit: str, iters: int, index_timeout: int, xerj_port: int, selected_engines=None, pinned_sha: str = ""):
    if selected_engines is None:
        selected_engines = [e for e in VALID_ENGINES if bins.get(e)]
    selected_set = set(selected_engines)
    name = corpus_cfg["name"]
    src = corpus_cfg["src"]
    sym = corpus_cfg["symbol"]
    path_from = corpus_cfg["callpath_from"]
    path_to = corpus_cfg["callpath_to"]
    phrase = corpus_cfg["phrase"]

    c_root = work_root / f"{mem_limit}_{name}"
    if c_root.exists():
        shutil.rmtree(c_root)
    c_root.mkdir(parents=True)

    ref_rev = pinned_sha or "HEAD"
    tracked = subprocess.check_output(["git", "-C", src, "ls-tree", "-r", "--name-only", ref_rev], text=True).splitlines()
    head_sha = subprocess.check_output(["git", "-C", src, "rev-parse", "--short", ref_rev], text=True).strip()
    out = {
        "corpus": {
            "name": name,
            "tracked_files": len(tracked),
            "head_sha": head_sha,
            "symbol": sym,
            "callpath": f"{path_from} -> {path_to}",
            "phrase": phrase,
            "memory_max": mem_limit,
            "memory_swap_max": "0",
        },
        "tools": {},
    }

    # ---- 1. Pure-TreeDB (treedb-repo-mcp, zero sidecars) ----
    if "treedb" in selected_set:
        print(f"[{mem_limit}][{name}] TreeDB (pure native, zero sidecars) ...", flush=True)
        repo_tdb = c_root / "repo_treedb"
        tdb_data = c_root / "data_treedb"
        git_clone_clean(src, repo_tdb, checkout_sha=pinned_sha)
        tdb_bin = bins["treedb"]
        tdb_cli_bin = bins.get("treedb_cli")

        tdb_idx = run_timed_capped(
            [tdb_bin, "sync", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--no-github"],
            mem_limit=mem_limit,
            timeout=index_timeout,
        )
        tdb_disk = dir_size_mib(tdb_data)
        print(
            f"[{mem_limit}][{name}]   TreeDB index: rc={tdb_idx['returncode']} oom={tdb_idx['oom_killed']} "
            f"time={tdb_idx['elapsed_s']}s cg_peak={tdb_idx.get('cgroup_peak_mib')} MiB "
            f"proc={tdb_idx.get('proc_peaks_mib')} ru_maxrss={tdb_idx['peak_rss_mib']} MiB disk={tdb_disk} MiB",
            flush=True,
        )

        if tdb_idx["returncode"] != 0:
            out["tools"]["treedb"] = {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": tdb_idx["returncode"],
                "oom_killed": tdb_idx["oom_killed"],
                "timed_out": tdb_idx["timed_out"],
                "cold_index_s": tdb_idx["elapsed_s"],
                "index_peak_rss_mib": tdb_idx["peak_rss_mib"],
                "cgroup_peak_mib": tdb_idx.get("cgroup_peak_mib"),
                "proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
                "disk_mib": tdb_disk,
                "error": tdb_idx["stderr"][-500:],
            }
        else:
            sock_path = str(c_root / "tdb.sock")
            if os.path.exists(sock_path):
                os.unlink(sock_path)
            tdb_daemon_unit = f"bench-tdb-{uuid.uuid4().hex[:10]}"
            daemon_cmd = cgroup_wrap(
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
                mem_limit=mem_limit,
                unit_name=tdb_daemon_unit,
            )
            daemon_proc = subprocess.Popen(daemon_cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            warm_rpc_queries = {}
            thin_cli_queries = {}
            daemon_rss = {}
            w_rpc_cold = {}
            w_rpc_cached = {}
            warm_rpc_fresh = {"found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
            thin_cli_fresh = {"ok": False, "found_new_caller": False, "elapsed_ms": None, "drift_false_proven": False}
            daemon_ok = True
            try:
                if not wait_for_socket(sock_path, timeout_s=30.0):
                    daemon_ok = False
                else:
                    warm_rpc_queries = {
                        "symbol": bench_unix_rpc(sock_path, "/cli/query", {"target": "symbol", "query": sym, "defs_only": True, "top_k": 10}, iters=iters),
                        "callers": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "top_k": 25}, iters=iters),
                        "impact_or_explain": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "blast_radius", "depth": 2, "top_k": 25}, iters=iters),
                        "callpath": bench_unix_rpc(sock_path, "/cli/graph", {"symbol": path_from, "target": path_to, "mode": "call_path"}, iters=iters),
                        "search": bench_unix_rpc(sock_path, "/cli/query", {"target": "phrase", "query": phrase, "collection": "repo", "top_k": 10}, iters=iters),
                    }
                    if tdb_cli_bin:
                        thin_cli_queries = {
                            "symbol": bench_query_direct([tdb_cli_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "symbol", "--defs-only", sym], iters=iters),
                            "callers": bench_query_direct([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym], iters=iters),
                            "impact_or_explain": bench_query_direct([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "blast_radius", "--depth", "2", "--symbol", sym], iters=iters),
                            "callpath": bench_query_direct([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "call_path", "--symbol", path_from, "--target", path_to], iters=iters),
                            "search": bench_query_direct([tdb_cli_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--target", "phrase", phrase], iters=iters),
                        }
                    fn1 = add_unindexed_branch_commit(repo_tdb, corpus_cfg, suffix=1)
                    w_rpc_cold = bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "ref": "HEAD", "top_k": 25}, warmup=0, iters=1)
                    w_rpc_out = w_rpc_cold.get("_last_stdout", "")
                    w_rpc_cached = bench_unix_rpc(sock_path, "/cli/graph", {"symbol": sym, "mode": "callers", "ref": "HEAD", "top_k": 25}, warmup=1, iters=min(iters, 10))
                    warm_rpc_fresh = {
                        "found_new_caller": fn1 in w_rpc_out,
                        "elapsed_ms": w_rpc_cold.get("p50_ms"),
                        "cached_overlay_p50_ms": w_rpc_cached.get("p50_ms"),
                        "drift_false_proven": ('"drift":false' in w_rpc_out) or ('"drift": false' in w_rpc_out),
                    }
                    if tdb_cli_bin:
                        fn2 = add_unindexed_branch_commit(repo_tdb, corpus_cfg, suffix=2)
                        t_cli_f = run_timed_direct([tdb_cli_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--socket", sock_path, "--mode", "callers", "--symbol", sym, "--ref", "HEAD"])
                        thin_cli_fresh = {
                            "ok": t_cli_f["returncode"] == 0,
                            "found_new_caller": fn2 in t_cli_f["stdout"],
                            "elapsed_ms": round(t_cli_f["elapsed_s"] * 1000.0, 2),
                            "drift_false_proven": ('"drift":false' in t_cli_f["stdout"]) or ('"drift": false' in t_cli_f["stdout"]),
                        }
                    d_pids = [daemon_proc.pid] + find_descendants(daemon_proc.pid)
                    for dp in d_pids:
                        st = read_proc_rss_mib(dp)
                        if st.get("vm_rss_mib", 0) > daemon_rss.get("vm_rss_mib", 0):
                            daemon_rss = st
                    if daemon_proc.poll() is not None:
                        daemon_ok = False
            finally:
                daemon_proc.terminate()
                try:
                    daemon_proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    daemon_proc.kill()
                    daemon_proc.wait()
                stop_scope_unit(tdb_daemon_unit)

            warm_rpc_ok = (
                daemon_ok
                and all(q.get("ok") for q in warm_rpc_queries.values())
                and bool(w_rpc_cold.get("ok"))
                and bool(w_rpc_cached.get("ok"))
            )
            thin_cli_ok = (
                warm_rpc_ok
                and (not tdb_cli_bin or (all(q.get("ok") for q in thin_cli_queries.values()) and bool(thin_cli_fresh.get("ok"))))
            )
            out["tools"]["treedb_warm_rpc"] = {
                "survived_cap": warm_rpc_ok,
                "oom_killed": False,
                "cold_index_s": tdb_idx["elapsed_s"],
                "index_peak_rss_mib": tdb_idx["peak_rss_mib"],
                "cgroup_peak_mib": tdb_idx.get("cgroup_peak_mib"),
                "proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
                "disk_mib": tdb_disk,
                "daemon_rss_mib": daemon_rss,
                "queries": strip_internal(warm_rpc_queries),
                "branch_freshness_without_reindex": warm_rpc_fresh,
            }
            if tdb_cli_bin:
                out["tools"]["treedb_thin_cli"] = {
                    "survived_cap": thin_cli_ok,
                    "oom_killed": False,
                    "cold_index_s": tdb_idx["elapsed_s"],
                    "index_peak_rss_mib": tdb_idx["peak_rss_mib"],
                    "cgroup_peak_mib": tdb_idx.get("cgroup_peak_mib"),
                    "proc_peaks_mib": tdb_idx.get("proc_peaks_mib", {}),
                    "disk_mib": tdb_disk,
                    "daemon_rss_mib": daemon_rss,
                    "queries": thin_cli_queries,
                    "branch_freshness_without_reindex": thin_cli_fresh,
                }
            print(f"[{mem_limit}][{name}]   TreeDB survived_cap={warm_rpc_ok} daemon_rss={daemon_rss}", flush=True)

        shutil.rmtree(repo_tdb, ignore_errors=True)
        shutil.rmtree(tdb_data, ignore_errors=True)

    # ---- 2. CodeGraph (v1.6.7) ----
    if "codegraph" in selected_set:
        print(f"[{mem_limit}][{name}] CodeGraph ...", flush=True)
        repo_cg = c_root / "repo_codegraph"
        git_clone_clean(src, repo_cg, checkout_sha=pinned_sha)
        cg_bin = bins["codegraph"]
        cg_idx = run_timed_capped([cg_bin, "init", "-y", "--local-only", str(repo_cg)], mem_limit=mem_limit, timeout=index_timeout)
        cg_disk = dir_size_mib(repo_cg / ".codegraph")
        print(
            f"[{mem_limit}][{name}]   CodeGraph index: rc={cg_idx['returncode']} oom={cg_idx['oom_killed']} "
            f"time={cg_idx['elapsed_s']}s cg_peak={cg_idx.get('cgroup_peak_mib')} MiB ru_maxrss={cg_idx['peak_rss_mib']} MiB disk={cg_disk} MiB",
            flush=True,
        )
        if cg_idx["returncode"] != 0:
            out["tools"]["codegraph"] = {
                "survived_cap": False,
                "fail_stage": "cold_index",
                "returncode": cg_idx["returncode"],
                "oom_killed": cg_idx["oom_killed"],
                "timed_out": cg_idx["timed_out"],
                "cold_index_s": cg_idx["elapsed_s"],
                "index_peak_rss_mib": cg_idx["peak_rss_mib"],
                "cgroup_peak_mib": cg_idx.get("cgroup_peak_mib"),
                "proc_peaks_mib": cg_idx.get("proc_peaks_mib", {}),
                "disk_mib": cg_disk,
                "error": cg_idx["stderr"][-500:],
            }
        else:
            cg_queries = {
                "symbol": bench_query_capped([cg_bin, "node", "-p", str(repo_cg), sym], mem_limit, cwd=str(repo_cg), iters=iters),
                "callers": bench_query_capped([cg_bin, "callers", "-p", str(repo_cg), sym], mem_limit, cwd=str(repo_cg), iters=iters),
                "impact_or_explain": bench_query_capped([cg_bin, "impact", "-p", str(repo_cg), "-d", "2", "-j", sym], mem_limit, cwd=str(repo_cg), iters=iters),
                "callpath": bench_query_capped([cg_bin, "explore", "-p", str(repo_cg), f"{path_from} to {path_to}"], mem_limit, cwd=str(repo_cg), iters=iters),
                "search": bench_query_capped([cg_bin, "query", "-p", str(repo_cg), phrase], mem_limit, cwd=str(repo_cg), iters=iters),
            }
            fn1 = add_unindexed_branch_commit(repo_cg, corpus_cfg, suffix=1)
            cg_fresh = run_timed_capped([cg_bin, "callers", "-p", str(repo_cg), sym], mem_limit, cwd=str(repo_cg), poll_proc=False)
            any_oom = any(q.get("oom_killed") for q in cg_queries.values()) or cg_fresh["oom_killed"]
            all_ok = all(q.get("ok") for q in cg_queries.values()) and cg_fresh["returncode"] == 0
            out["tools"]["codegraph"] = {
                "survived_cap": (not any_oom) and all_ok,
                "oom_killed": any_oom,
                "cold_index_s": cg_idx["elapsed_s"],
                "index_peak_rss_mib": cg_idx["peak_rss_mib"],
                "cgroup_peak_mib": cg_idx.get("cgroup_peak_mib"),
                "proc_peaks_mib": cg_idx.get("proc_peaks_mib", {}),
                "disk_mib": cg_disk,
                "queries": cg_queries,
                "branch_freshness_without_reindex": {
                    "found_new_caller": fn1 in cg_fresh["stdout"],
                    "elapsed_ms": round(cg_fresh["elapsed_s"] * 1000.0, 2),
                    "drift_false_proven": False,
                },
            }
        shutil.rmtree(repo_cg, ignore_errors=True)

    # ---- 3. CodeDB (v0.2.5864) ----
    if "codedb" in selected_set:
        print(f"[{mem_limit}][{name}] CodeDB ...", flush=True)
        repo_cdb = c_root / "repo_codedb"
        cdb_home = c_root / "home_codedb"
        cdb_home.mkdir()
        git_clone_clean(src, repo_cdb, checkout_sha=pinned_sha)
        cdb_bin = bins["codedb"]
        cdb_env = os.environ.copy()
        cdb_env["HOME"] = str(cdb_home)
        cdb_env["CODEDB_NO_TELEMETRY"] = "1"
        try:
            cdb_idx = run_timed_capped([cdb_bin, str(repo_cdb), "reindex", "--no-telemetry"], mem_limit=mem_limit, env=cdb_env, timeout=index_timeout)
            cdb_disk = dir_size_mib(cdb_home / ".codedb")
            print(
                f"[{mem_limit}][{name}]   CodeDB index: rc={cdb_idx['returncode']} oom={cdb_idx['oom_killed']} "
                f"time={cdb_idx['elapsed_s']}s cg_peak={cdb_idx.get('cgroup_peak_mib')} MiB ru_maxrss={cdb_idx['peak_rss_mib']} MiB disk={cdb_disk} MiB",
                flush=True,
            )
            if cdb_idx["returncode"] != 0:
                out["tools"]["codedb"] = {
                    "survived_cap": False,
                    "fail_stage": "cold_index",
                    "returncode": cdb_idx["returncode"],
                    "oom_killed": cdb_idx["oom_killed"],
                    "timed_out": cdb_idx["timed_out"],
                    "cold_index_s": cdb_idx["elapsed_s"],
                    "index_peak_rss_mib": cdb_idx["peak_rss_mib"],
                    "cgroup_peak_mib": cdb_idx.get("cgroup_peak_mib"),
                    "proc_peaks_mib": cdb_idx.get("proc_peaks_mib", {}),
                    "disk_mib": cdb_disk,
                    "error": cdb_idx["stderr"][-500:],
                }
            else:
                cdb_queries = {
                    "symbol": bench_query_capped([cdb_bin, str(repo_cdb), "symbol", sym, "--no-telemetry"], mem_limit, env=cdb_env, iters=iters),
                    "callers": bench_query_capped([cdb_bin, str(repo_cdb), "callers", sym, "--no-telemetry"], mem_limit, env=cdb_env, iters=iters),
                    "impact_or_explain": bench_query_capped([cdb_bin, str(repo_cdb), "explain", sym, "--no-telemetry"], mem_limit, env=cdb_env, iters=iters),
                    "callpath": bench_query_capped([cdb_bin, str(repo_cdb), "callpath", path_from, path_to, "--no-telemetry"], mem_limit, env=cdb_env, iters=iters),
                    "search": bench_query_capped([cdb_bin, str(repo_cdb), "search", phrase, "--no-telemetry"], mem_limit, env=cdb_env, iters=iters),
                }
                fn1 = add_unindexed_branch_commit(repo_cdb, corpus_cfg, suffix=1)
                cdb_fresh = run_timed_capped([cdb_bin, str(repo_cdb), "callers", sym, "--no-telemetry"], mem_limit, env=cdb_env, poll_proc=False)
                any_oom = any(q.get("oom_killed") for q in cdb_queries.values()) or cdb_fresh["oom_killed"]
                all_q_ok = all(q.get("ok") for q in cdb_queries.values()) and cdb_fresh["returncode"] == 0
                out["tools"]["codedb"] = {
                    "survived_cap": (not any_oom) and all_q_ok,
                    "oom_killed": any_oom,
                    "cold_index_s": cdb_idx["elapsed_s"],
                    "index_peak_rss_mib": cdb_idx["peak_rss_mib"],
                    "cgroup_peak_mib": cdb_idx.get("cgroup_peak_mib"),
                    "proc_peaks_mib": cdb_idx.get("proc_peaks_mib", {}),
                    "disk_mib": cdb_disk,
                    "queries": cdb_queries,
                    "branch_freshness_without_reindex": {
                        "found_new_caller": fn1 in cdb_fresh["stdout"],
                        "elapsed_ms": round(cdb_fresh["elapsed_s"] * 1000.0, 2),
                        "drift_false_proven": False,
                    },
                }
        finally:
            stop_codedb_daemon(cdb_bin, cdb_env, cdb_home, repo_cdb)
            shutil.rmtree(repo_cdb, ignore_errors=True)
            shutil.rmtree(cdb_home, ignore_errors=True)

    # ---- 4. XERJ (v1.0.0-rc.105, lexical mode, no AST call graph) ----
    if "xerj" in selected_set and bins.get("xerj"):
        print(f"[{mem_limit}][{name}] XERJ (lexical mode, no AST call graph) ...", flush=True)
        xerj_res = run_xerj_under_cap(corpus_cfg, bins["xerj"], c_root, mem_limit, iters, index_timeout, xerj_port)
        out["tools"]["xerj"] = xerj_res
        print(
            f"[{mem_limit}][{name}]   XERJ: survived={xerj_res.get('survived_cap')} oom={xerj_res.get('oom_killed')} "
            f"time={xerj_res.get('cold_index_s')}s cg_peak={xerj_res.get('cgroup_peak_mib')} MiB disk={xerj_res.get('disk_mib')} MiB",
            flush=True,
        )

    # ---- 5. codebase-memory-mcp (DeusData/codebase-memory-mcp, C + SQLite WAL) ----
    if "codebase_memory" in selected_set and bins.get("codebase_memory"):
        print(f"[{mem_limit}][{name}] codebase-memory-mcp (C + SQLite WAL) ...", flush=True)
        cbm_res = run_cbm_under_cap(corpus_cfg, bins["codebase_memory"], c_root, mem_limit, iters, index_timeout, pinned_sha=pinned_sha)
        out["tools"]["codebase_memory"] = cbm_res
        print(
            f"[{mem_limit}][{name}]   codebase-memory-mcp: survived={cbm_res.get('survived_cap')} oom={cbm_res.get('oom_killed')} "
            f"time={cbm_res.get('cold_index_s')}s cg_peak={cbm_res.get('cgroup_peak_mib')} MiB disk={cbm_res.get('disk_mib')} MiB",
            flush=True,
        )

    shutil.rmtree(c_root, ignore_errors=True)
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
    ap.add_argument("--corpora", default="all", help="Comma-separated corpus names (kubernetes,linux) or 'all'")
    ap.add_argument("--merge-into", default="", help="Existing results.json to preserve unselected engines and merge into")
    ap.add_argument("--k8s-src", default="")
    ap.add_argument("--linux-src", default="")
    ap.add_argument("--work-dir", default="/tmp/bench_w3/work_survival")
    ap.add_argument("--out", default="/tmp/bench_w3/laptop_survival_results.json")
    ap.add_argument("--mem-limits", default="4G,24G", help="Comma-separated MemoryMax tiers (e.g. 4G,24G)")
    ap.add_argument("--mem-limit", default="", help="Single MemoryMax tier override")
    ap.add_argument("--iters", type=int, default=10)
    ap.add_argument("--index-timeout", type=int, default=1800)
    args = ap.parse_args()

    mem_limits = [args.mem_limit.strip()] if args.mem_limit.strip() else [m.strip() for m in args.mem_limits.split(",") if m.strip()]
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
        existing = json.loads(Path(args.merge_into).read_text(encoding="utf-8"))
        for t in existing.get("tiers", []):
            for c in t.get("corpora", []):
                cname = c.get("corpus", {}).get("name")
                sha = c.get("corpus", {}).get("head_sha")
                if cname and sha and cname not in pinned_shas:
                    pinned_shas[cname] = sha

    all_corpora = [
        {
            "name": "kubernetes",
            "src": args.k8s_src,
            "symbol": "NewSharedIndexInformer",
            "callpath_from": "NewSharedIndexInformer",
            "callpath_to": "NewSharedIndexInformerWithOptions",
            "phrase": "NewSharedIndexInformerWithOptions",
            "fresh_file": "staging/src/k8s.io/client-go/tools/cache/bench_freshness_tmp.go",
            "fresh_lang": "go",
            "fresh_pkg": "cache",
        },
        {
            "name": "linux",
            "src": args.linux_src,
            "symbol": "vfs_read",
            "callpath_from": "ksys_read",
            "callpath_to": "vfs_read",
            "phrase": "EXPORT_SYMBOL(vfs_read)",
            "fresh_file": "fs/bench_freshness_tmp.c",
            "fresh_lang": "c",
            "fresh_pkg": "",
        },
    ]
    if args.corpora and args.corpora.strip().lower() != "all":
        want_c = {c.strip() for c in args.corpora.split(",") if c.strip()}
        corpora = [c for c in all_corpora if c["name"] in want_c]
    else:
        corpora = all_corpora
    for c in corpora:
        if not c["src"]:
            raise SystemExit(f"Corpus '{c['name']}' selected, but its source path flag (--k8s-src / --linux-src) was not provided.")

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
        "cgroup": {
            "enforcement": "systemd-run --user --scope --quiet -p MemoryMax=<TIER> -p MemorySwapMax=0",
            "memory_tiers": mem_limits,
            "memory_swap_max": "0",
        },
        "versions": versions,
        "iters": args.iters,
        "tiers": [],
    }

    work_root = Path(args.work_dir)
    work_root.mkdir(parents=True, exist_ok=True)
    xerj_port = 19220
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    for mem_limit in mem_limits:
        tier_obj = {"memory_max": mem_limit, "memory_swap_max": "0", "corpora": []}
        results["tiers"].append(tier_obj)
        for c in corpora:
            sha = pinned_shas.get(c["name"], "")
            print(f"=== Running {mem_limit} No-Swap Tier | Corpus: {c['name']} (engines={selected_engines}, pinned_sha={sha or 'HEAD'}) ===", flush=True)
            res = run_corpus(c, bins, work_root, mem_limit, args.iters, args.index_timeout, xerj_port, selected_engines=selected_engines, pinned_sha=sha)
            xerj_port += 1
            tier_obj["corpora"].append(res)
            to_write = merge_survival_results(existing, results, selected_engines) if existing is not None else results
            out_path.write_text(json.dumps(to_write, indent=2) + "\n", encoding="utf-8")

    print(f"Wrote {out_path}", flush=True)


if __name__ == "__main__":
    main()
