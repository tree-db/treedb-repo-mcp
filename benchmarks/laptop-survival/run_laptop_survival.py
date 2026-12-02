#!/usr/bin/env python3
"""
Two-Tier No-Swap Memory Survival Benchmark (4 GiB Laptop Cap + 24 GiB Workstation Cap):
  Pure-TreeDB treedb-repo-mcp (zero sidecars)
  vs. CodeGraph (v1.6.7)
  vs. CodeDB (v0.2.5864)
  vs. XERJ (v1.0.0-rc.105, lexical mode, no AST call graph)

Runs every cold index and persistent daemon under a kernel-enforced Linux cgroup v2
memory cap with zero swap:
  systemd-run --user --scope --quiet -p MemoryMax=<TIER> -p MemorySwapMax=0 -- ...

Tests two large production monorepos across both tiers:
  1. kubernetes/kubernetes (~32k tracked files, Go)
  2. torvalds/linux (~97k tracked files, C)

Records cgroup memory.peak, /proc/<pid>/status (VmHWM, RssAnon, RssFile), and
/usr/bin/time -v ru_maxrss transparently.
"""

import argparse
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
                for cp in find_descendants(p.pid):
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


def git_clone_clean(src: str, dst: Path):
    if dst.exists():
        shutil.rmtree(dst)
    subprocess.run(["git", "clone", "-q", "--local", src, str(dst)], check=True)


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


def run_corpus(corpus_cfg: dict, bins: dict, work_root: Path, mem_limit: str, iters: int, index_timeout: int, xerj_port: int):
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

    tracked = subprocess.check_output(["git", "-C", src, "ls-files"], text=True).splitlines()
    head_sha = subprocess.check_output(["git", "-C", src, "rev-parse", "--short", "HEAD"], text=True).strip()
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
    print(f"[{mem_limit}][{name}] 1/4 TreeDB (pure native, zero sidecars) ...", flush=True)
    repo_tdb = c_root / "repo_treedb"
    tdb_data = c_root / "data_treedb"
    git_clone_clean(src, repo_tdb)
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
                    # Measure thin C CLI directly (no per-call systemd-run overhead) while daemon stays cgroup-capped.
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
                # Read actual treedb daemon child PID (systemd-run spawns it)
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
        print(f"[{mem_limit}][{name}]   TreeDB survived_cap={all_ok} daemon_rss={daemon_rss}", flush=True)

    shutil.rmtree(repo_tdb, ignore_errors=True)
    shutil.rmtree(tdb_data, ignore_errors=True)

    # ---- 2. CodeGraph (v1.6.7) ----
    print(f"[{mem_limit}][{name}] 2/4 CodeGraph v1.6.7 ...", flush=True)
    repo_cg = c_root / "repo_codegraph"
    git_clone_clean(src, repo_cg)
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
    print(f"[{mem_limit}][{name}] 3/4 CodeDB v0.2.5864 ...", flush=True)
    repo_cdb = c_root / "repo_codedb"
    cdb_home = c_root / "home_codedb"
    cdb_home.mkdir()
    git_clone_clean(src, repo_cdb)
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
    if bins.get("xerj"):
        print(f"[{mem_limit}][{name}] 4/4 XERJ (lexical mode, no AST call graph) ...", flush=True)
        xerj_res = run_xerj_under_cap(corpus_cfg, bins["xerj"], c_root, mem_limit, iters, index_timeout, xerj_port)
        out["tools"]["xerj"] = xerj_res
        print(
            f"[{mem_limit}][{name}]   XERJ: survived={xerj_res.get('survived_cap')} oom={xerj_res.get('oom_killed')} "
            f"time={xerj_res.get('cold_index_s')}s cg_peak={xerj_res.get('cgroup_peak_mib')} MiB disk={xerj_res.get('disk_mib')} MiB",
            flush=True,
        )

    shutil.rmtree(c_root, ignore_errors=True)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--treedb-bin", required=True)
    ap.add_argument("--treedb-cli-bin", default="")
    ap.add_argument("--codegraph-bin", required=True)
    ap.add_argument("--codedb-bin", required=True)
    ap.add_argument("--xerj-bin", default="")
    ap.add_argument("--k8s-src", required=True)
    ap.add_argument("--linux-src", required=True)
    ap.add_argument("--work-dir", default="/tmp/bench_w3/work_survival")
    ap.add_argument("--out", default="/tmp/bench_w3/laptop_survival_results.json")
    ap.add_argument("--mem-limits", default="4G,24G", help="Comma-separated MemoryMax tiers (e.g. 4G,24G)")
    ap.add_argument("--mem-limit", default="", help="Single MemoryMax tier override")
    ap.add_argument("--iters", type=int, default=10)
    ap.add_argument("--index-timeout", type=int, default=1800)
    args = ap.parse_args()

    mem_limits = [args.mem_limit.strip()] if args.mem_limit.strip() else [m.strip() for m in args.mem_limits.split(",") if m.strip()]
    bins = {
        "treedb": args.treedb_bin,
        "treedb_cli": args.treedb_cli_bin or None,
        "codegraph": args.codegraph_bin,
        "codedb": args.codedb_bin,
        "xerj": args.xerj_bin or None,
    }
    corpora = [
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
        "versions": {
            "treedb": subprocess.check_output([args.treedb_bin, "version"], text=True).strip(),
            "codegraph": subprocess.check_output([args.codegraph_bin, "--version"], text=True).strip(),
            "codedb": subprocess.check_output([args.codedb_bin, "--version"], text=True).strip(),
            **({"xerj": subprocess.check_output([args.xerj_bin, "--version"], text=True).strip()} if args.xerj_bin else {}),
        },
        "iters": args.iters,
        "tiers": [],
    }

    work_root = Path(args.work_dir)
    work_root.mkdir(parents=True, exist_ok=True)
    xerj_port = 19220
    for mem_limit in mem_limits:
        tier_obj = {"memory_max": mem_limit, "memory_swap_max": "0", "corpora": []}
        results["tiers"].append(tier_obj)
        for c in corpora:
            print(f"=== Running {mem_limit} No-Swap Tier | Corpus: {c['name']} ===", flush=True)
            res = run_corpus(c, bins, work_root, mem_limit, args.iters, args.index_timeout, xerj_port)
            xerj_port += 1
            tier_obj["corpora"].append(res)
            Path(args.out).write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")

    print(f"Wrote {args.out}", flush=True)


if __name__ == "__main__":
    main()
