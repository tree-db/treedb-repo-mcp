#!/usr/bin/env python3
"""Opt-in parallel file-sharded PR review runner (TREEDB_REVIEW_PARALLEL_SHARDS=1).

Partitions multi-file PRs (>= 2 changed production files) into parallel cold Pi
workers so each shard reviews one primary changed file with its own bounded
context instead of accumulating one large quadratic replay prefix across all files.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import subprocess
import time
import urllib.request
from pathlib import Path
from typing import Any


def _is_test_path(path: str) -> bool:
    low = path.lower()
    return (
        low.endswith("_test.go")
        or low.startswith(("test/", "tests/"))
        or "/test/" in low
        or "/tests/" in low
        or low.endswith((".test.ts", ".spec.ts", ".test.js", ".spec.js"))
    )


def fetch_changed_prod_files(mcp_url: str, repo: str, base_sha: str, head_sha: str) -> list[str]:
    files: list[str] = []
    seen: set[str] = set()
    offset = 0
    page_token = ""
    while True:
        args: dict[str, Any] = {
            "repo": repo,
            "base_ref": base_sha,
            "ref": head_sha,
            "view": "outline",
        }
        if offset > 0:
            args["offset"] = offset
            args["page_token"] = page_token
        payload = json.dumps(
            {
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/call",
                "params": {"name": "review_context", "arguments": args},
            }
        ).encode("utf-8")
        req = urllib.request.Request(
            mcp_url,
            data=payload,
            headers={
                "Content-Type": "application/json",
                "Accept": "application/json, text/event-stream",
            },
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=30) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
        body_obj: dict[str, Any] = {}
        for line in raw.splitlines():
            line = line.strip()
            if line.startswith("data:"):
                line = line[5:].strip()
            if line.startswith("{"):
                try:
                    body_obj = json.loads(line)
                    break
                except json.JSONDecodeError:
                    continue
        if body_obj.get("error"):
            raise RuntimeError(f"review_context JSON-RPC error at offset {offset}: {body_obj['error']}")
        result = body_obj.get("result")
        if not isinstance(result, dict) or result.get("isError"):
            raise RuntimeError(f"review_context tool error at offset {offset}: {result}")
        content_items = result.get("content")
        if not isinstance(content_items, list) or not content_items or not isinstance(content_items[0].get("text"), str):
            raise RuntimeError(f"review_context missing text content at offset {offset}")
        outline = json.loads(content_items[0]["text"])
        snap = outline.get("snapshot")
        if (
            not isinstance(snap, dict)
            or snap.get("drift") is not False
            or str(snap.get("base_commit") or "").lower() != base_sha.lower()
            or str(snap.get("verified_commit") or "").lower() != head_sha.lower()
        ):
            raise RuntimeError(f"review_context snapshot verification failed at offset {offset}: {snap}")
        for cf in outline.get("changed_files") or []:
            path = cf.get("path", "")
            if path and path not in seen and cf.get("status") != "D" and not cf.get("binary") and not _is_test_path(path):
                seen.add(path)
                files.append(path)
        next_off = outline.get("next_offset")
        tok = outline.get("page_token")
        if isinstance(next_off, int) and next_off > offset and isinstance(tok, str) and tok:
            offset = next_off
            page_token = tok
        else:
            break
    return files


def run_one_shard(
    *,
    shard_idx: int,
    focus_files: list[str],
    repo: str,
    pr_num: int,
    base_sha: str,
    head_sha: str,
    cwd: str,
    model: str,
    provider: str,
    thinking: str,
    skill_text: str,
    env: dict[str, str],
    out_dir: Path,
    timeout_sec: int,
) -> dict[str, Any]:
    focus_list = ", ".join(f"`{p}`" for p in focus_files)
    prompt = (
        f"Review pull request #{pr_num} in repository `{repo}` comparing base commit `{base_sha}` to head commit `{head_sha}`.\n"
        f"SHARD SCOPE: Focus strictly on defects rooted in {focus_list} (you may inspect callers/callees in other files to verify invariants).\n"
        f"Follow the `treedb-code-review` playbook strictly using TreeDB MCP tools.\n"
        f"Report only concrete, verified defects in your assigned file(s) with exact path and 1-based line at `{head_sha}`, or state clearly if zero defects exist."
    )
    out_jsonl = out_dir / f"shard_{shard_idx}.jsonl"
    out_err = out_dir / f"shard_{shard_idx}.stderr"
    t0 = time.time()
    try:
        with out_jsonl.open("w") as fout, out_err.open("w") as ferr:
            proc = subprocess.run(
                [
                    "pi",
                    "--provider",
                    provider,
                    "--model",
                    model,
                    "--thinking",
                    thinking,
                    "--mode",
                    "json",
                    "--no-session",
                    "--no-builtin-tools",
                    "--exclude-tools",
                    "codemode",
                    "--append-system-prompt",
                    skill_text,
                    "-p",
                    prompt,
                ],
                cwd=cwd,
                env=env,
                stdout=fout,
                stderr=ferr,
                timeout=timeout_sec,
            )
        rc = proc.returncode
    except subprocess.TimeoutExpired:
        rc = 124
    elapsed = time.time() - t0

    reqs = 0
    cache_read = 0
    inp = 0
    out_tok = 0
    usd = 0.0
    errs = 0
    spills = 0
    final_text = ""
    with out_jsonl.open() as fj:
        for line in fj:
            line = line.strip()
            if not line.startswith("{"):
                continue
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                continue
            if ev.get("type") == "message_end":
                msg = ev.get("message") or {}
                role = msg.get("role")
                if role == "assistant":
                    u = msg.get("usage") or {}
                    if u:
                        reqs += 1
                        inp += u.get("input", 0)
                        cache_read += u.get("cacheRead", 0)
                        out_tok += u.get("output", 0)
                        usd += float((u.get("cost") or {}).get("total") or 0.0)
                    for part in msg.get("content") or []:
                        if part.get("type") == "text" and part.get("text"):
                            final_text = part["text"]
                elif role == "toolResult":
                    if msg.get("isError"):
                        errs += 1
                    for part in msg.get("content") or []:
                        txt = part.get("text", "")
                        if "output truncated" in txt.lower() or ("saved to" in txt.lower() and "/tmp/" in txt):
                            spills += 1
    return {
        "shard": shard_idx,
        "focus_files": focus_files,
        "rc": rc,
        "elapsed_sec": round(elapsed, 1),
        "reqs": reqs,
        "cache_read": cache_read,
        "input": inp,
        "output": out_tok,
        "usd": usd,
        "errors": errs,
        "spills": spills,
        "final_text": final_text,
    }


def main() -> None:
    ap = argparse.ArgumentParser(description="Parallel file-sharded TreeDB PR review runner")
    ap.add_argument("--mcp-url", required=True)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--pr", type=int, required=True)
    ap.add_argument("--base", required=True)
    ap.add_argument("--head", required=True)
    ap.add_argument("--cwd", required=True)
    ap.add_argument("--skill", required=True)
    ap.add_argument("--out-dir", required=True)
    ap.add_argument("--provider", default="openrouter")
    ap.add_argument("--model", default="mistralai/mistral-5-nano")
    ap.add_argument("--thinking", default="low")
    ap.add_argument("--max-shards", type=int, default=3)
    ap.add_argument("--timeout", type=int, default=240)
    args = ap.parse_args()

    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    skill_text = Path(args.skill).read_text()

    prod_files = fetch_changed_prod_files(args.mcp_url, args.repo, args.base, args.head)
    if not prod_files:
        prod_files = ["(all changed files)"]
    num_shards = min(len(prod_files), max(1, args.max_shards))
    buckets: list[list[str]] = [[] for _ in range(num_shards)]
    for i, path in enumerate(prod_files):
        buckets[i % num_shards].append(path)

    env = os.environ.copy()
    env["TREEDB_MCP_URL"] = args.mcp_url
    env.setdefault("TREEDB_REVIEW_REUSE", "1")
    env.setdefault("TREEDB_REVIEW_BOUND_RANGES", "1")
    env.setdefault("TREEDB_REVIEW_PREGATHER", "1")
    env.setdefault("TREEDB_PI_AUTO_MEMORY", "0")
    env.setdefault("TREEDB_PI_PUSH", "0")

    wall_t0 = time.time()
    results: list[dict[str, Any]] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=num_shards) as pool:
        futs = [
            pool.submit(
                run_one_shard,
                shard_idx=idx,
                focus_files=bucket,
                repo=args.repo,
                pr_num=args.pr,
                base_sha=args.base,
                head_sha=args.head,
                cwd=args.cwd,
                model=args.model,
                provider=args.provider,
                thinking=args.thinking,
                skill_text=skill_text,
                env=env,
                out_dir=out_dir,
                timeout_sec=args.timeout,
            )
            for idx, bucket in enumerate(buckets)
        ]
        for fut in concurrent.futures.as_completed(futs):
            results.append(fut.result())
    results.sort(key=lambda r: r["shard"])
    wall_sec = round(time.time() - wall_t0, 1)

    summary = {
        "repo": args.repo,
        "pr": args.pr,
        "model": args.model,
        "thinking": args.thinking,
        "shards": len(results),
        "wall_sec": wall_sec,
        "total_reqs": sum(r["reqs"] for r in results),
        "total_cache_read": sum(r["cache_read"] for r in results),
        "total_input": sum(r["input"] for r in results),
        "total_output": sum(r["output"] for r in results),
        "total_usd": round(sum(r["usd"] for r in results), 6),
        "total_errors": sum(r["errors"] for r in results),
        "total_spills": sum(r["spills"] for r in results),
        "per_shard": results,
    }
    failed_shards = [r["shard"] for r in results if r.get("rc", 0) != 0]
    summary["failed_shards"] = failed_shards
    (out_dir / "sharded_summary.json").write_text(json.dumps(summary, indent=2))
    print(json.dumps({k: v for k, v in summary.items() if k != "per_shard"}))
    if failed_shards:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
