#!/usr/bin/env python3
"""
Reproducible bare-metal head-to-head benchmark:
  treedb-repo-mcp vs. CodeGraph (colbymchenry/codegraph) vs. CodeDB (justrach/codedb)

Measures identically on clean local git clones:
  1. Cold index wall-clock time (s) & peak indexing RSS (MiB via /usr/bin/time -v)
  2. On-disk index footprint (MiB via du -sb)
  3. Warmed CLI query latency (p50/p95 ms over N iterations) & peak query RSS (MiB):
     - symbol lookup
     - callers (who calls X)
     - blast_radius / impact / explain
     - call_path (A -> B)
     - phrase / full-text search
  4. Live unindexed feature-branch commit freshness test (commit a new caller without
     re-indexing and check whether each tool finds it).
"""

import argparse
import json
import os
import platform
import re
import shutil
import statistics
import subprocess
import time
from pathlib import Path

MAX_RSS_RE = re.compile(r"Maximum resident set size \(kbytes\):\s*(\d+)")


def run_timed(cmd, cwd=None, env=None, timeout=600):
    full_cmd = ["/usr/bin/time", "-v"] + cmd
    t0 = time.perf_counter()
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


def bench_query(cmd, cwd=None, env=None, warmup=2, iters=10, timeout=60):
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


def git_clone_clean(src: str, dst: Path):
    if dst.exists():
        shutil.rmtree(dst)
    subprocess.run(
        ["git", "clone", "--quiet", src, str(dst)],
        check=True,
    )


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


def run_corpus(corpus_cfg, bins, work_root: Path, iters: int):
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

    # Create 3 isolated clean git clones so no tool's index files pollute another tool.
    repo_tdb = c_root / "repo_treedb"
    repo_cg = c_root / "repo_codegraph"
    repo_cdb = c_root / "repo_codedb"
    git_clone_clean(src, repo_tdb)
    git_clone_clean(src, repo_cg)
    git_clone_clean(src, repo_cdb)

    # Count tracked files & repo size
    tracked = subprocess.check_output(["git", "-C", str(repo_tdb), "ls-files"], text=True).splitlines()
    corpus_info = {
        "name": name,
        "tracked_files": len(tracked),
        "head_sha": subprocess.check_output(["git", "-C", str(repo_tdb), "rev-parse", "--short", "HEAD"], text=True).strip(),
        "symbol": sym,
        "callpath": f"{path_from} -> {path_to}",
        "phrase": phrase,
    }

    out = {"corpus": corpus_info, "tools": {}}

    # ---- 1. TreeDB (treedb-repo-mcp) ----
    tdb_data = c_root / "data_treedb"
    tdb_bin = bins["treedb"]
    tdb_idx = run_timed([tdb_bin, "sync", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--no-github"])
    tdb_disk = dir_size_mib(tdb_data)
    tdb_queries = {
        "symbol": bench_query([tdb_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--target", "symbol", "--defs-only", sym], iters=iters),
        "callers": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "callers", "--symbol", sym], iters=iters),
        "impact_or_explain": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "blast_radius", "--depth", "2", "--symbol", sym], iters=iters),
        "callpath": bench_query([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "call_path", "--symbol", path_from, "--target", path_to], iters=iters),
        "search": bench_query([tdb_bin, "query", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--target", "phrase", phrase], iters=iters),
    }
    add_unindexed_branch_commit(repo_tdb, fresh_rel, fresh_pkg, sym)
    tdb_fresh = run_timed([tdb_bin, "graph", "--repo", str(repo_tdb), "--data-dir", str(tdb_data), "--mode", "callers", "--symbol", sym, "--ref", "HEAD"])
    out["tools"]["treedb"] = {
        "index_ok": tdb_idx["returncode"] == 0,
        "cold_index_s": round(tdb_idx["elapsed_s"], 3),
        "index_peak_rss_mib": round(tdb_idx["peak_rss_mib"], 2) if tdb_idx["peak_rss_mib"] else None,
        "disk_mib": tdb_disk,
        "queries": tdb_queries,
        "branch_freshness_without_reindex": {
            "found_new_caller": "BenchFreshnessBranchCallSite" in tdb_fresh["stdout"],
            "elapsed_ms": round(tdb_fresh["elapsed_s"] * 1000.0, 2),
            "drift_false_proven": '"drift": false' in tdb_fresh["stdout"],
        },
    }

    # ---- 2. CodeGraph (colbymchenry/codegraph) ----
    cg_bin = bins["codegraph"]
    cg_idx = run_timed([cg_bin, "init", "-y", "--local-only", str(repo_cg)])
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
        "disk_mib": cg_disk,
        "queries": cg_queries,
        "branch_freshness_without_reindex": {
            "found_new_caller": "BenchFreshnessBranchCallSite" in cg_fresh["stdout"],
            "elapsed_ms": round(cg_fresh["elapsed_s"] * 1000.0, 2),
            "drift_false_proven": False,
        },
    }

    # ---- 3. CodeDB (justrach/codedb) ----
    cdb_bin = bins["codedb"]
    cdb_home = c_root / "home_codedb"
    cdb_home.mkdir()
    cdb_env = os.environ.copy()
    cdb_env["HOME"] = str(cdb_home)
    cdb_env["CODEDB_NO_TELEMETRY"] = "1"
    cdb_idx = run_timed([cdb_bin, str(repo_cdb), "reindex", "--no-telemetry"], env=cdb_env)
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
        "disk_mib": cdb_disk,
        "queries": cdb_queries,
        "branch_freshness_without_reindex": {
            "found_new_caller": "BenchFreshnessBranchCallSite" in cdb_fresh["stdout"],
            "elapsed_ms": round(cdb_fresh["elapsed_s"] * 1000.0, 2),
            "drift_false_proven": False,
        },
    }

    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--treedb-bin", required=True)
    ap.add_argument("--codegraph-bin", required=True)
    ap.add_argument("--codedb-bin", required=True)
    ap.add_argument("--work-dir", default="/tmp/bench_vs_cg_cdb/work")
    ap.add_argument("--out", default="/tmp/bench_vs_cg_cdb/results.json")
    ap.add_argument("--iters", type=int, default=10)
    ap.add_argument("--repo-mcp-src", default="/mnt/fast4tb/treedb-mcp/mirrors/snissn__treedb-repo-mcp")
    ap.add_argument("--gomap-src", default="/mnt/fast4tb/treedb-mcp/mirrors/snissn__gomap")
    args = ap.parse_args()

    bins = {
        "treedb": args.treedb_bin,
        "codegraph": args.codegraph_bin,
        "codedb": args.codedb_bin,
    }
    corpora = [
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

    results = {
        "host": {
            "hostname": platform.node(),
            "platform": platform.platform(),
            "cpu_count": os.cpu_count(),
            "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        },
        "versions": {
            "treedb": subprocess.check_output([args.treedb_bin, "version"], text=True).strip(),
            "codegraph": subprocess.check_output([args.codegraph_bin, "--version"], text=True).strip(),
            "codedb": subprocess.check_output([args.codedb_bin, "--version"], text=True).strip(),
        },
        "iters": args.iters,
        "corpora": [],
    }

    work_root = Path(args.work_dir)
    work_root.mkdir(parents=True, exist_ok=True)
    for c in corpora:
        print(f"=== Running corpus: {c['name']} ===", flush=True)
        res = run_corpus(c, bins, work_root, args.iters)
        results["corpora"].append(res)

    out_path = Path(args.out)
    out_path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
    print(f"Wrote {out_path}", flush=True)


if __name__ == "__main__":
    main()
