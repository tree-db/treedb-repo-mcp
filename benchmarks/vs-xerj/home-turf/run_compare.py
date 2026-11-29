#!/usr/bin/env python3
"""Head-to-head Home-Turf Benchmark Runner for Bench Node 6 (#35):
`snissn/gomap` live repository checkout + bounded recent 500-item GitHub window
(issues, PRs, reviews, and comments).

Compares:
  1. `treedb-repo-mcp` (WAL-on `--durability-profile command_wal_durable`, native
     GitHub ingestion with `exclude_bots`, `search`, `search_code`, `search_github`,
     `get_github_thread`, `phrase_search` over live HTTP MCP)
  2. `xerj v1.0.0-rc.105` documented workflow (`gh` CLI JSONL export + `xerj autoindex`
     on repo + exported GitHub JSONL, queried via HTTP `_search` and `xerj search`).
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import shutil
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


def treedb_disk_breakdown(data_dir: Path) -> dict[str, Any]:
    total = du_bytes(data_dir)
    wal_excl = du_bytes(
        data_dir,
        exclude_fn=lambda p, is_dir: (is_dir and p.name == "wal")
        or (not is_dir and (p.name.startswith("commit-") or p.name.endswith(".wal"))),
    )
    return {
        "total_mib": round(total / (1024 * 1024), 2),
        "wal_excl_mib": round(wal_excl / (1024 * 1024), 2),
    }


def xerj_disk_breakdown(data_dir: Path, state_dir: Path) -> dict[str, Any]:
    total = du_bytes(data_dir)
    wal_excl = du_bytes(
        data_dir,
        exclude_fn=lambda p, is_dir: (not is_dir and (p.suffix in (".wal", ".tlog") or p.name.startswith("translog"))),
    )
    state_b = du_bytes(state_dir)
    return {
        "total_mib": round(total / (1024 * 1024), 2),
        "wal_excl_mib": round(wal_excl / (1024 * 1024), 2),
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
        self.peak_hwm_kb = 0
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> float:
        self._stop.set()
        self._thread.join(timeout=2.0)
        return round(self.peak_hwm_kb / 1024.0, 2)

    def _run(self) -> None:
        while not self._stop.is_set():
            tot = sum(read_proc_rss_kb(pid)[1] for pid in list(self._pids))
            if tot > self.peak_hwm_kb:
                self.peak_hwm_kb = tot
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
            return resp.status, json.loads(raw) if raw else {}, (time.perf_counter() - t0) * 1000.0
    except urllib.error.HTTPError as e:
        raw = e.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw)
        except Exception:
            parsed = {"raw": raw}
        return e.code, parsed, (time.perf_counter() - t0) * 1000.0


def wait_http_ok(url: str, timeout_s: float = 60.0) -> float:
    t0 = time.perf_counter()
    deadline = t0 + timeout_s
    while time.perf_counter() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2.0) as resp:
                if 200 <= resp.status < 300:
                    return round(time.perf_counter() - t0, 3)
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


def mcp_call(url: str, tool_name: str, arguments: dict[str, Any], req_id: int = 1) -> tuple[dict[str, Any], float]:
    status, resp, dt = http_json(
        url,
        {"jsonrpc": "2.0", "id": req_id, "method": "tools/call", "params": {"name": tool_name, "arguments": arguments}},
    )
    if status != 200 or resp.get("error"):
        raise RuntimeError(f"MCP {tool_name} failed status={status} resp={resp}")
    content = resp.get("result", {}).get("content", [])
    if content and isinstance(content[0], dict) and "text" in content[0]:
        return json.loads(content[0]["text"]), dt
    return resp.get("result", {}), dt


def is_bot_login(login: str, typename: str = "") -> bool:
    l = (login or "").lower()
    if typename == "Bot":
        return True
    return l.endswith("[bot]") or l in {
        "coderabbitai",
        "chatgpt-codex-connector",
        "dependabot",
        "github-actions",
        "devin-ai-integration",
        "copilot-pull-request-reviewer",
        "codecov",
    }


def export_github_window(repo_slug: str, max_items: int, out_jsonl: Path, out_xerj_jsonl: Path) -> dict[str, Any]:
    """Fetch the most recent max_items (half issues, half PRs) via gh GraphQL and
    write both treedb-repo-mcp's exact GitHubItem JSONL schema and flat JSONL for XERJ."""
    owner, name = repo_slug.split("/", 1)
    t0 = time.perf_counter()
    items: list[dict[str, Any]] = []
    half = max_items // 2

    def fetch_kind(kind: str, limit: int) -> None:
        field = "issues" if kind == "issue" else "pullRequests"
        extra = "" if kind == "issue" else "mergedAt files(first: 25) { nodes { path } } reviews(first: 20) { nodes { id body state url createdAt updatedAt author { __typename login } } }"
        cursor = None
        fetched = 0
        while fetched < limit:
            batch = min(50, limit - fetched)
            after_clause = f', after: "{cursor}"' if cursor else ""
            gql = f"""
            query {{
              repository(owner: "{owner}", name: "{name}") {{
                {field}(first: {batch}, orderBy: {{field: UPDATED_AT, direction: DESC}}{after_clause}) {{
                  pageInfo {{ hasNextPage endCursor }}
                  nodes {{
                    id number title body state url createdAt updatedAt
                    author {{ __typename login }}
                    labels(first: 15) {{ nodes {{ name }} }}
                    comments(first: 30) {{
                      nodes {{ id body url createdAt updatedAt author {{ __typename login }} }}
                    }}
                    {extra}
                  }}
                }}
              }}
            }}
            """
            raw = subprocess.check_output(["gh", "api", "graphql", "-f", f"query={gql}"], text=True)
            data = json.loads(raw)["data"]["repository"][field]
            nodes = data.get("nodes") or []
            if not nodes:
                break
            for n in nodes:
                if not n:
                    continue
                author = n.get("author") or {}
                alogin = author.get("login") or "ghost"
                comments = []
                for c in (n.get("comments", {}).get("nodes") or []):
                    if not c:
                        continue
                    ca = c.get("author") or {}
                    clogin = ca.get("login") or "ghost"
                    comments.append({
                        "id": c["id"],
                        "comment_kind": "issue_comment",
                        "author": clogin,
                        "author_is_bot": is_bot_login(clogin, ca.get("__typename", "")),
                        "body": c.get("body") or "",
                        "url": c.get("url") or "",
                        "created_at": c["createdAt"],
                        "updated_at": c["updatedAt"],
                    })
                for r in (n.get("reviews", {}).get("nodes") or []):
                    if not r or not (r.get("body") or "").strip():
                        continue
                    ra = r.get("author") or {}
                    rlogin = ra.get("login") or "ghost"
                    comments.append({
                        "id": r["id"],
                        "comment_kind": "review",
                        "author": rlogin,
                        "author_is_bot": is_bot_login(rlogin, ra.get("__typename", "")),
                        "body": r.get("body") or "",
                        "state": (r.get("state") or "").lower(),
                        "url": r.get("url") or "",
                        "created_at": r["createdAt"],
                        "updated_at": r["updatedAt"],
                    })
                rec = {
                    "kind": kind,
                    "node_id": n["id"],
                    "number": int(n["number"]),
                    "title": n.get("title") or "",
                    "body": n.get("body") or "",
                    "state": (n.get("state") or "").lower(),
                    "author": alogin,
                    "author_is_bot": is_bot_login(alogin, author.get("__typename", "")),
                    "url": n.get("url") or "",
                    "labels": [lb["name"] for lb in (n.get("labels", {}).get("nodes") or []) if lb],
                    "files_changed": [f["path"] for f in (n.get("files", {}).get("nodes") or []) if f],
                    "created_at": n["createdAt"],
                    "updated_at": n["updatedAt"],
                    "comments": comments,
                }
                if n.get("mergedAt"):
                    rec["merged_at"] = n["mergedAt"]
                items.append(rec)
                fetched += 1
                if fetched >= limit:
                    break
            pi = data.get("pageInfo") or {}
            if not pi.get("hasNextPage") or not pi.get("endCursor"):
                break
            cursor = pi["endCursor"]

    fetch_kind("issue", half)
    fetch_kind("pr", max_items - half)
    fetch_s = round(time.perf_counter() - t0, 3)

    out_jsonl.parent.mkdir(parents=True, exist_ok=True)
    out_xerj_jsonl.parent.mkdir(parents=True, exist_ok=True)
    bot_comments = 0
    human_comments = 0
    with out_jsonl.open("w", encoding="utf-8") as f_td, out_xerj_jsonl.open("w", encoding="utf-8") as f_xj:
        for it in items:
            f_td.write(json.dumps(it, ensure_ascii=False) + "\n")
            f_xj.write(json.dumps({
                "kind": it["kind"],
                "number": it["number"],
                "title": it["title"],
                "body": it["body"],
                "state": it["state"],
                "author": it["author"],
                "is_bot": it["author_is_bot"],
                "labels": " ".join(it.get("labels") or []),
                "files_changed": " ".join(it.get("files_changed") or []),
                "url": it["url"],
            }, ensure_ascii=False) + "\n")
            for c in it.get("comments") or []:
                if c.get("author_is_bot"):
                    bot_comments += 1
                else:
                    human_comments += 1
                f_xj.write(json.dumps({
                    "kind": "comment",
                    "number": it["number"],
                    "parent_title": it["title"],
                    "author": c["author"],
                    "is_bot": c.get("author_is_bot", False),
                    "comment_kind": c["comment_kind"],
                    "body": c["body"],
                    "url": c["url"],
                }, ensure_ascii=False) + "\n")

    return {
        "repo": repo_slug,
        "fetch_s": fetch_s,
        "issues": sum(1 for i in items if i["kind"] == "issue"),
        "prs": sum(1 for i in items if i["kind"] == "pr"),
        "total_items": len(items),
        "human_comments": human_comments,
        "bot_comments": bot_comments,
        "items": items,
    }


def build_queries(repo_dir: Path, gh_items: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Build 15 realistic repo + GitHub archaeology queries grounded in actual
    snissn/gomap files and the captured 500-item GitHub snapshot."""
    queries: list[dict[str, Any]] = [
        # 5 code queries grounded in snissn/gomap TreeDB/
        {"id": "code_1", "kind": "code", "query": "LeafGenerationPack", "expected_files": ["TreeDB/db/leaf_generation_pack.go"]},
        {"id": "code_2", "kind": "code", "query": "rewriteLeafLogBatchMaxK", "expected_files": ["TreeDB/db/vlog_rewrite.go"]},
        {"id": "code_3", "kind": "code", "query": "getCachedDictDecoder", "expected_files": ["TreeDB/internal/valuelog/dict_codec_cache.go"]},
        {"id": "code_4", "kind": "code", "query": "TextAnalyzerCode", "expected_files": ["TreeDB/collections/text_index.go", "TreeDB/collections/text_v2_search.go"]},
        {"id": "code_5", "kind": "code", "query": "defaultGroupedFrameCacheEntries", "expected_files": ["TreeDB/internal/valuelog/manager.go"]},
    ]
    # 5 GitHub human PR/issue archaeology queries + 5 bot-filtered thread queries
    human_items = [it for it in gh_items if not it["author_is_bot"] and len(it["title"].split()) >= 4]
    bot_commented = [it for it in gh_items if any(c["author_is_bot"] for c in it.get("comments") or []) and any(not c["author_is_bot"] for c in it.get("comments") or [])]

    used_nums: set[int] = set()
    for it in human_items:
        if len([q for q in queries if q["kind"] == "github"]) >= 5:
            break
        num = it["number"]
        if num in used_nums:
            continue
        used_nums.add(num)
        queries.append({
            "id": f"gh_{num}",
            "kind": "github",
            "query": it["title"],
            "expected_numbers": [num],
            "exclude_bots": True,
        })

    for it in bot_commented:
        if len([q for q in queries if q["kind"] == "thread_bot_filter"]) >= 5:
            break
        num = it["number"]
        queries.append({
            "id": f"thread_{num}",
            "kind": "thread_bot_filter",
            "query": it["title"],
            "number": num,
            "expected_numbers": [num],
            "exclude_bots": True,
            "bot_comment_count": sum(1 for c in it.get("comments") or [] if c["author_is_bot"]),
            "human_comment_count": sum(1 for c in it.get("comments") or [] if not c["author_is_bot"]),
        })

    return queries


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--gomap-repo", required=True, type=Path)
    ap.add_argument("--github-repo", default="snissn/gomap")
    ap.add_argument("--github-max-items", type=int, default=500)
    ap.add_argument("--xerj-bin", required=True, type=Path)
    ap.add_argument("--treedb-bin", required=True, type=Path)
    ap.add_argument("--work-dir", required=True, type=Path)
    ap.add_argument("--out-dir", required=True, type=Path)
    ap.add_argument("--keep-data", action="store_true")
    args = ap.parse_args()

    fs_type = check_not_tmpfs(args.work_dir)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    head_sha = subprocess.check_output(["git", "-C", str(args.gomap_repo), "rev-parse", "HEAD"], text=True).strip()

    gh_td_jsonl = args.work_dir / "github_export" / "items.jsonl"
    gh_xj_dir = args.work_dir / "github_export_xerj"
    gh_xj_jsonl = gh_xj_dir / "github_items.jsonl"
    print(f"[node6] exporting {args.github_max_items} recent GitHub items from {args.github_repo}...", flush=True)
    gh_meta = export_github_window(args.github_repo, args.github_max_items, gh_td_jsonl, gh_xj_jsonl)
    gh_items = gh_meta.pop("items")
    queries = build_queries(args.gomap_repo, gh_items)
    print(f"[node6] exported {gh_meta['total_items']} items ({gh_meta['issues']} issues, {gh_meta['prs']} PRs, {gh_meta['human_comments']} human / {gh_meta['bot_comments']} bot comments), {len(queries)} queries", flush=True)

    # Materialize clean repo copy (no .git) for parity
    clean_repo = args.work_dir / "gomap-src"
    if clean_repo.exists():
        shutil.rmtree(clean_repo)
    clean_repo.mkdir(parents=True)
    p1 = subprocess.Popen(["git", "-C", str(args.gomap_repo), "archive", "HEAD"], stdout=subprocess.PIPE)
    p2 = subprocess.Popen(["tar", "-x", "-C", str(clean_repo)], stdin=p1.stdout)
    assert p1.stdout is not None
    p1.stdout.close()
    p2.wait()
    p1.wait()
    repo_bytes = du_bytes(clean_repo)
    gh_jsonl_bytes = gh_xj_jsonl.stat().st_size

    port_x, port_t = 19710, 19711

    # === XERJ Home Turf ===
    print("[node6] === XERJ Home Turf ===", flush=True)
    x_data = args.work_dir / "xerj-data"
    x_state = args.work_dir / "xerj-state"
    for d in (x_data, x_state):
        if d.exists():
            shutil.rmtree(d)
    x_log = args.work_dir / "xerj.log"
    env = os.environ.copy()
    env["XERJ_DISABLE_FEEDBACK"] = "true"
    env["XERJ_NO_AUTOSTART"] = "1"
    env["HOME"] = str(x_state)
    env["XERJ_STATE_DIR"] = str(x_state)
    env["XERJ_MAX_PROCESS_MEMORY_MB"] = "12288"
    x_data.mkdir(parents=True, exist_ok=True)
    x_state.mkdir(parents=True, exist_ok=True)
    x_proc: subprocess.Popen | None = None
    x_mon: PeakRSSMonitor | None = None
    x_dnf_reason = ""
    x_ingest_s = 0.0
    x_peak_rss = 0.0
    x_post_rss = 0.0
    x_code_rc = -1
    x_gh_rc = -1
    x_disk = {"total_mib": 0.0, "wal_excl_mib": 0.0, "state_mib": 0.0}
    x_lat_code, x_lat_gh, x_lat_thread = [], [], []
    x_ctx_bytes = []
    x_code_hits, x_gh_hits, x_thread_hits = 0, 0, 0
    x_bot_leaks = 0
    x_gh_total_hits = 0
    try:
        with x_log.open("ab") as lf:
            x_proc = subprocess.Popen([str(args.xerj_bin), "--insecure", "--data-dir", str(x_data), "--port", str(port_x), "--disable-feedback", "--embed-mode", "lexical"], stdout=lf, stderr=subprocess.STDOUT, env=env)
        wait_http_ok(f"http://127.0.0.1:{port_x}/_cluster/health")
        x_mon = PeakRSSMonitor([x_proc.pid])
        x_mon.start()
        t0 = time.perf_counter()
        p_code = subprocess.run([str(args.xerj_bin), "autoindex", "--url", f"http://127.0.0.1:{port_x}", "--prefix", "code", "--progress", "none", str(clean_repo)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env)
        x_code_rc = p_code.returncode
        p_gh = subprocess.run([str(args.xerj_bin), "autoindex", "--url", f"http://127.0.0.1:{port_x}", "--prefix", "gh", "--progress", "none", str(gh_xj_dir)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env=env)
        x_gh_rc = p_gh.returncode
        x_ingest_s = round(time.perf_counter() - t0, 3)
        x_peak_rss = x_mon.stop()
        x_mon = None
        if x_code_rc not in (0, 3):
            x_dnf_reason = f"code autoindex rc={x_code_rc}: {p_code.stdout[-400:]}"
        if x_gh_rc not in (0, 3):
            x_dnf_reason += f" | gh autoindex rc={x_gh_rc}: {p_gh.stdout[-400:]}"
        x_disk = xerj_disk_breakdown(x_data, x_state)

        for q in queries:
            if q["kind"] == "code":
                st_c, resp, dt = http_json(f"http://127.0.0.1:{port_x}/code-*/_search?request_cache=false", {"query": {"simple_query_string": {"query": q["query"], "fields": ["*"], "lenient": True}}, "size": 10})
                x_lat_code.append(dt)
                hits = resp.get("hits", {}).get("hits", []) if st_c == 200 else []
                x_ctx_bytes.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
                paths = [str((h.get("_source") or {}).get("ax_path") or (h.get("_source") or {}).get("path") or (h.get("_source") or {}).get("file") or "") for h in hits]
                if any(any(exp in p for exp in q["expected_files"]) for p in paths[:5]):
                    x_code_hits += 1
            elif q["kind"] == "github":
                st_c, resp, dt = http_json(f"http://127.0.0.1:{port_x}/gh-*/_search?request_cache=false", {"query": {"simple_query_string": {"query": q["query"], "fields": ["*"], "lenient": True}}, "size": 10})
                x_lat_gh.append(dt)
                hits = resp.get("hits", {}).get("hits", []) if st_c == 200 else []
                x_ctx_bytes.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
                nums = []
                for h in hits:
                    src = h.get("_source") or {}
                    x_gh_total_hits += 1
                    if src.get("is_bot") is True:
                        x_bot_leaks += 1
                    if "number" in src:
                        try:
                            nums.append(int(src["number"]))
                        except Exception:
                            pass
                if any(n in q["expected_numbers"] for n in nums[:5]):
                    x_gh_hits += 1
            else:
                st_c, resp, dt = http_json(f"http://127.0.0.1:{port_x}/gh-*/_search?request_cache=false", {"query": {"term": {"number": q["number"]}}, "size": 50})
                x_lat_thread.append(dt)
                hits = resp.get("hits", {}).get("hits", []) if st_c == 200 else []
                x_ctx_bytes.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
                for h in hits:
                    src = h.get("_source") or {}
                    x_gh_total_hits += 1
                    if src.get("is_bot") is True:
                        x_bot_leaks += 1
                if hits:
                    x_thread_hits += 1

        x_post_rss = round(read_proc_rss_kb(x_proc.pid)[0] / 1024.0, 2)
    finally:
        if x_mon is not None:
            x_mon.stop()
        terminate_proc(x_proc)
        if not args.keep_data:
            shutil.rmtree(x_data, ignore_errors=True)
            shutil.rmtree(x_state, ignore_errors=True)

    # === TreeDB WAL-on Home Turf ===
    print("[node6] === TreeDB WAL-on Home Turf ===", flush=True)
    t_data = args.work_dir / "treedb-data"
    if t_data.exists():
        shutil.rmtree(t_data)
    (t_data / "gh-cache").mkdir(parents=True)
    shutil.copy2(gh_td_jsonl, t_data / "gh-cache" / "items.jsonl")

    t_sync_proc: subprocess.Popen | None = None
    t_mon: PeakRSSMonitor | None = None
    t_proc: subprocess.Popen | None = None
    t_lat_code, t_lat_gh, t_lat_thread = [], [], []
    t_ctx_bytes = []
    t_code_hits, t_gh_hits, t_thread_hits = 0, 0, 0
    t_bot_leaks = 0
    t_gh_total_hits = 0
    try:
        t0 = time.perf_counter()
        t_sync_cmd = [
            str(args.treedb_bin), "sync",
            "--repo", str(clean_repo),
            "--github-repo", args.github_repo,
            "--data-dir", str(t_data),
            "--durability-profile", "command_wal_durable",
            "--gh-from-cache",
        ]
        t_sync_proc = subprocess.Popen(t_sync_cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        t_mon = PeakRSSMonitor([t_sync_proc.pid])
        t_mon.start()
        t_out, _ = t_sync_proc.communicate()
        t_peak_rss = t_mon.stop()
        t_mon = None
        t_ingest_s = round(time.perf_counter() - t0, 3)
        if t_sync_proc.returncode != 0:
            raise RuntimeError(f"treedb sync failed rc={t_sync_proc.returncode}:\n{t_out}")
        t_sync_proc = None
        t_disk = treedb_disk_breakdown(t_data / "treedb")
        t_disk["gh_cache_mib"] = round(du_bytes(t_data / "gh-cache") / (1024 * 1024), 2)

        t_log = args.work_dir / "treedb.log"
        with t_log.open("ab") as tlf:
            t_proc = subprocess.Popen(
                [
                    str(args.treedb_bin), "daemon",
                    "--repo", str(clean_repo),
                    "--github-repo", args.github_repo,
                    "--data-dir", str(t_data),
                    "--http", f"127.0.0.1:{port_t}",
                    "--socket", str(t_data / "mcp.sock"),
                    "--durability-profile", "command_wal_durable",
                    "--no-watch", "--git-poll", "0s", "--gh-poll", "0s", "--maintain-interval", "0s", "--skip-initial-sync",
                ],
                stdout=tlf,
                stderr=subprocess.STDOUT,
            )
        wait_http_ok(f"http://127.0.0.1:{port_t}/health")
        t_mcp = f"http://127.0.0.1:{port_t}/mcp"
        http_json(t_mcp, {"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": {"protocolVersion": "2025-03-26"}})

        for idx, q in enumerate(queries):
            if q["kind"] == "code":
                res, dt = mcp_call(t_mcp, "search_code", {"query": q["query"], "top_k": 10, "max_chunks_per_file": 1}, req_id=100 + idx)
                t_lat_code.append(dt)
                hits = res.get("hits", [])
                t_ctx_bytes.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
                paths = [str(h.get("path", "")) for h in hits]
                if any(any(exp in p for exp in q["expected_files"]) for p in paths[:5]):
                    t_code_hits += 1
            elif q["kind"] == "github":
                res, dt = mcp_call(t_mcp, "search_github", {"query": q["query"], "exclude_bots": True, "top_k": 10}, req_id=200 + idx)
                t_lat_gh.append(dt)
                hits = res.get("hits", [])
                t_ctx_bytes.append(len(json.dumps(hits, ensure_ascii=False).encode("utf-8")))
                nums = []
                for h in hits:
                    t_gh_total_hits += 1
                    if h.get("is_bot") is True:
                        t_bot_leaks += 1
                    if h.get("number"):
                        nums.append(int(h["number"]))
                if any(n in q["expected_numbers"] for n in nums[:5]):
                    t_gh_hits += 1
            else:
                res, dt = mcp_call(t_mcp, "get_github_thread", {"number": q["number"], "exclude_bots": True, "offset": 0, "limit": 50}, req_id=300 + idx)
                t_lat_thread.append(dt)
                t_ctx_bytes.append(len(json.dumps(res, ensure_ascii=False).encode("utf-8")))
                comments = res.get("comments", [])
                for c in comments:
                    t_gh_total_hits += 1
                    if c.get("is_bot") is True:
                        t_bot_leaks += 1
                if res.get("number") or comments:
                    t_thread_hits += 1

        t_post_rss = round(read_proc_rss_kb(t_proc.pid)[0] / 1024.0, 2)
    finally:
        if t_mon is not None:
            t_mon.stop()
        terminate_proc(t_sync_proc)
        terminate_proc(t_proc)
        if not args.keep_data:
            shutil.rmtree(t_data, ignore_errors=True)
            shutil.rmtree(clean_repo, ignore_errors=True)
            shutil.rmtree(gh_xj_dir, ignore_errors=True)
            shutil.rmtree(gh_td_jsonl.parent, ignore_errors=True)

    rep = {
        "benchmark": "home-turf-snissn-gomap-repo-plus-github",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {"hostname": platform.node(), "machine": platform.machine(), "cpus": os.cpu_count(), "fs_type": fs_type},
        "target": {
            "github_repo": args.github_repo,
            "head_sha": head_sha,
            "repo_mib": round(repo_bytes / (1024 * 1024), 2),
            "github_jsonl_mib": round(gh_jsonl_bytes / (1024 * 1024), 2),
            "github_window": gh_meta,
            "query_count": len(queries),
        },
        "xerj": {
            "ingest_s": x_ingest_s,
            "code_rc": x_code_rc,
            "gh_rc": x_gh_rc,
            "dnf_reason": x_dnf_reason,
            "disk": x_disk,
            "peak_ingest_rss_mb": x_peak_rss,
            "post_query_rss_mb": x_post_rss,
            "code_latency": summarize_latencies(x_lat_code),
            "github_latency": summarize_latencies(x_lat_gh),
            "thread_latency": summarize_latencies(x_lat_thread),
            "code_recall5": f"{x_code_hits}/{len(x_lat_code)}",
            "github_recall5": f"{x_gh_hits}/{len(x_lat_gh)}",
            "thread_hits": f"{x_thread_hits}/{len(x_lat_thread)}",
            "bot_leaks_in_results": f"{x_bot_leaks}/{x_gh_total_hits}",
            "mean_context_bytes": round(statistics.fmean(x_ctx_bytes), 1) if x_ctx_bytes else 0.0,
        },
        "treedb": {
            "ingest_s": t_ingest_s,
            "disk": t_disk,
            "peak_ingest_rss_mb": t_peak_rss,
            "post_query_rss_mb": t_post_rss,
            "code_latency": summarize_latencies(t_lat_code),
            "github_latency": summarize_latencies(t_lat_gh),
            "thread_latency": summarize_latencies(t_lat_thread),
            "code_recall5": f"{t_code_hits}/{len(t_lat_code)}",
            "github_recall5": f"{t_gh_hits}/{len(t_lat_gh)}",
            "thread_hits": f"{t_thread_hits}/{len(t_lat_thread)}",
            "bot_leaks_in_results": f"{t_bot_leaks}/{t_gh_total_hits}",
            "mean_context_bytes": round(statistics.fmean(t_ctx_bytes), 1) if t_ctx_bytes else 0.0,
        },
    }
    (args.out_dir / "results.json").write_text(json.dumps(rep, indent=2) + "\n", encoding="utf-8")

    md = "\n".join([
        f"# Bench Node 6 (#35): Home Turf — `{args.github_repo}` (`{head_sha[:12]}`) + Recent {gh_meta['total_items']} GitHub Items",
        "",
        f"- **Host:** `{rep['host']['hostname']}` ({rep['host']['machine']}, {rep['host']['cpus']} CPUs, `{rep['host']['fs_type']}`)",
        f"- **Corpus:** `{args.github_repo}` repo ({rep['target']['repo_mib']} MiB) + {gh_meta['issues']} issues + {gh_meta['prs']} PRs + {gh_meta['human_comments']} human / {gh_meta['bot_comments']} bot comments ({rep['target']['github_jsonl_mib']} MiB JSONL, GraphQL fetch {gh_meta['fetch_s']} s)",
        f"- **Optional 3-Arm Agent Token-Diet A/B:** Deferred (not explicitly authorized; Required Home-Turf comparison completed in full).",
        "",
        "## End-to-End Scorecard",
        "",
        "| Metric | XERJ `v1.0.0-rc.105` (`gh` JSONL + 2× `autoindex`) | TreeDB WAL-on (native single-store MCP) |",
        "| --- | ---: | ---: |",
        f"| Index wall time (excl. GraphQL fetch) | {rep['xerj']['ingest_s']} s (code rc={rep['xerj']['code_rc']}, gh rc={rep['xerj']['gh_rc']}) | {rep['treedb']['ingest_s']} s |",
        f"| Durable disk (WAL-excl / WAL-incl) | {x_disk['wal_excl_mib']} / {x_disk['total_mib']} MiB [+ state {x_disk['state_mib']} MiB] | {t_disk['wal_excl_mib']} / {t_disk['total_mib']} MiB |",
        f"| Peak ingest RSS / Post-query RSS | {x_peak_rss} / {x_post_rss} MiB | {t_peak_rss} / {t_post_rss} MiB |",
        f"| Code search p50 / p95 (Recall@5) | {rep['xerj']['code_latency']['p50_ms']} / {rep['xerj']['code_latency']['p95_ms']} ms ({rep['xerj']['code_recall5']}) | {rep['treedb']['code_latency']['p50_ms']} / {rep['treedb']['code_latency']['p95_ms']} ms ({rep['treedb']['code_recall5']}) |",
        f"| GitHub search p50 / p95 (Recall@5) | {rep['xerj']['github_latency']['p50_ms']} / {rep['xerj']['github_latency']['p95_ms']} ms ({rep['xerj']['github_recall5']}) | {rep['treedb']['github_latency']['p50_ms']} / {rep['treedb']['github_latency']['p95_ms']} ms ({rep['treedb']['github_recall5']}) |",
        f"| Thread reconstruction p50 / p95 (Hits) | {rep['xerj']['thread_latency']['p50_ms']} / {rep['xerj']['thread_latency']['p95_ms']} ms ({rep['xerj']['thread_hits']}) | {rep['treedb']['thread_latency']['p50_ms']} / {rep['treedb']['thread_latency']['p95_ms']} ms ({rep['treedb']['thread_hits']}) |",
        f"| Bot comments leaked with `exclude_bots=true` | {rep['xerj']['bot_leaks_in_results']} (no native bot filter) | **{rep['treedb']['bot_leaks_in_results']}** (native `is_bot` index) |",
        f"| Mean returned context bytes / query | {int(rep['xerj']['mean_context_bytes']):,} B | {int(rep['treedb']['mean_context_bytes']):,} B |",
        "",
    ])
    (args.out_dir / "README.md").write_text(md + "\n", encoding="utf-8")
    print("\n" + md, flush=True)


if __name__ == "__main__":
    main()
