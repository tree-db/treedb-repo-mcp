#!/usr/bin/env python3
import argparse
import concurrent.futures
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from collections import defaultdict
from pathlib import Path

SCRATCH = Path(__file__).resolve().parent
sys.path.insert(0, str(SCRATCH))

from run_fast5_benches import (  # noqa: E402
    DaemonPool,
    MANIFEST_PATH,
    REPOS_DIR,
    grade_csb,
    grade_multifile,
    validate_preflight,
)

DEFAULT_CODEX_BIN = shutil.which("codex") or "codex"

CODEX_TREEDB_PLAYBOOK = (
    "## TreeDB MCP-First Parallel Playbook\n"
    "You have a pre-indexed local `treedb` MCP server (`find_symbol`, `code_graph`, `phrase_search`, `search_code`, `get_file_context`) "
    "that indexes ALL source code AND Cython (`.pyx`/`.pxd`/`.pyx.tp`), `.c.src`, `.cue`, `go.mod`, `.bzl`/`BUILD`, `.glade`/`.ui`, `.svelte`, and `.yml` files.\n"
    "PRO TIP — O(1) DIRECTORY & GLOB FILE LISTING: call `search_code(path_prefix=\"dir/\", path_glob=\"*stem1*,*stem2*\", exclude_tests=true, top_k=50)` WITH NO `query` "
    "(use stem globs like `*PipelineTranslat*,*ExecutableStage*,*argkmin*,*profiler*` — shorter canonical filenames rank first!).\n"
    "EFFICIENCY & HIGH-RECALL RULES: Use `treedb` MCP tools FIRST in 2-3 parallel batched waves (4-6 total tool calls):\n"
    "- Turn 1 (2-3 batched MCP calls IN PARALLEL): "
    "`search_code(path_prefix=..., path_glob=\"*stem1*,*stem2*\", exclude_tests=true, top_k=50)` + "
    "`phrase_search(phrases=[...], exclude_tests=true, top_k=25)` (up to 6 identifiers/terms/config keys in ONE call) + "
    "`find_symbol(names=[...], defs_only=true, include_body=true)` (up to 10 symbols in ONE call; inspect `caller_files`!).\n"
    "- Turn 2 (1-2 batched calls IN PARALLEL): "
    "`code_graph(symbols=[...], mode='call_tree', include_tests=false)` (2-hop callers, callees, and `impact.impacted_files`) + "
    "ONE batched `get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}, ...])` across <=8 tight spans (<=45 lines each, never bare full-file paths!).\n"
    "- Optional <=1 Shell Check ONLY if needed: NEVER run shell `cat`/`sed`/`rg` to read code already indexed in `treedb`; ONLY run a single fast `git ls-files` command if a directory named in the prompt was moved/renamed in the repo OR to verify sibling build/template wiring (`setup.py`, `Cargo.toml`, `.service`, UI/reducer/kernel subdirs).\n"
    "- Multi-Layer Completeness & Precision: when an issue optimizes or wires a compiled Cython/Rust/C++ kernel or daemon/UI pipeline, inspect and include BOTH the high-level caller AND the underlying compiled kernel/template/dispatcher/package-init/build files (including any new sibling module/template path directly implied by existing templates when extending a kernel family, plus UI features/reducers/pages and PyO3/daemon layers), while excluding unrelated OS/platform siblings.\n"
    "- Match the language's symbol naming style (`Receiver.Method` in Go; primary class/struct/trait/function + key methods in Java/Python/Rust/C++). For `chain`, include ordered steps for EVERY subsystem/flow requested in the prompt.\n"
)


def build_codex_prompt(task: dict, arm: str) -> str:
    if task["suite"] == "codescalebench":
        header = (
            "You are a senior staff engineer completing a read-only closed-world codebase analysis task. "
            "Do NOT modify any files in the repository. Completeness AND precision both matter.\n"
            "Your FINAL response MUST be ONLY a valid JSON object (no surrounding prose) matching the exact schema "
            "in the task instructions (`files`, `symbols`, `chain`, `text`)."
        )
        body = f"Repository checked out at workspace root: `{task['repo']}`\n\n{task['instruction']}"
    else:
        header = (
            "You are a senior software engineer performing read-only multi-file impact & root-cause localization "
            "for a complex real-world engineering issue. Do NOT modify any files in the repository. "
            "Many issues require modifying 4-16 files across packages. Trace ALL affected source files "
            "(excluding tests unless required) and key symbols — avoid both missing files and listing irrelevant files.\n"
            "Your FINAL response MUST be ONLY a valid JSON object (no surrounding prose): "
            '`{"files": ["relative/path1", ...], "symbols": ["Symbol1", ...], "explanation": "..."}`.'
        )
        body = (
            f"Repository: `{task['repo']}`\nIssue ID: `{task['task_id']}`\n\n"
            f"Problem Statement:\n{task['problem_statement']}\n\n"
            "Find ALL source files (excluding tests unless required) and key symbols that must be modified to resolve this issue, "
            "and output ONLY the final JSON object."
        )
    if arm == "treedb":
        return f"{header}\n\n{CODEX_TREEDB_PLAYBOOK}\n\n{body}"
    return f"{header}\n\n{body}"


def make_isolated_codex_home(tmp_root: Path, treedb_bin: str = "", repo_dir: Path = None, idx_dir: Path = None) -> Path:
    home = tmp_root / "codex_home"
    home.mkdir(parents=True, exist_ok=True)
    src_codex = Path.home() / ".codex"
    for fname in ("auth.json", "models_cache.json"):
        src = src_codex / fname
        if src.exists():
            dst = home / fname
            shutil.copy2(src, dst)
            if fname == "auth.json":
                os.chmod(dst, 0o600)
    cfg_lines = []
    if treedb_bin and repo_dir is not None and idx_dir is not None:
        cfg_lines.append("[mcp_servers.treedb]")
        cfg_lines.append(f'command = "{treedb_bin}"')
        args_list = ["mcp", "--repo", str(repo_dir), "--data-dir", str(idx_dir), "--readonly", "--code-only"]
        cfg_lines.append("args = " + json.dumps(args_list))
        cfg_lines.append("startup_timeout_sec = 15")
        cfg_lines.append("tool_timeout_sec = 30")
    (home / "config.toml").write_text("\n".join(cfg_lines) + "\n", encoding="utf-8")
    return home


def run_codex_trial(
    codex_bin: str,
    model: str,
    effort: str,
    arm: str,
    repo_dir: Path,
    prompt: str,
    treedb_bin: str = "",
    idx_dir: Path = None,
    timeout_s: int = 240,
) -> dict:
    t0 = time.perf_counter()
    with tempfile.TemporaryDirectory(prefix="codex_trial_") as td:
        td_path = Path(td)
        codex_home = make_isolated_codex_home(
            td_path,
            treedb_bin=treedb_bin if arm == "treedb" else "",
            repo_dir=repo_dir if arm == "treedb" else None,
            idx_dir=idx_dir if arm == "treedb" else None,
        )
        last_msg_path = td_path / "last_message.txt"

        cmd = [
            codex_bin,
            "exec",
            "-m", model,
            "-c", f'model_reasoning_effort="{effort}"',
            "--ephemeral",
            "--skip-git-repo-check",
            "--dangerously-bypass-approvals-and-sandbox",
            "--json",
            "-o", str(last_msg_path),
            "-C", str(repo_dir),
            prompt,
        ]
        env = os.environ.copy()
        env["CODEX_HOME"] = str(codex_home)
        # Keep Node/NPX quiet and avoid inheriting unwanted config overrides
        proc = subprocess.run(
            cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            timeout=timeout_s,
        )
        wall_s = round(time.perf_counter() - t0, 3)

        input_tokens = 0
        cached_input_tokens = 0
        cache_write_tokens = 0
        output_tokens = 0
        reasoning_output_tokens = 0
        turns = 0
        tool_calls = 0
        mcp_tool_calls = 0
        shell_calls = 0
        tool_counts = defaultdict(int)
        tool_bytes = defaultdict(int)
        last_agent_msg = ""
        errors = []

        for raw_line in proc.stdout.splitlines():
            line = raw_line.strip()
            if not line or not line.startswith("{"):
                continue
            try:
                ev = json.loads(line)
            except Exception:
                continue
            etype = ev.get("type", "")
            if etype == "turn.completed":
                turns += 1
                u = ev.get("usage") or {}
                input_tokens += int(u.get("input_tokens", 0) or 0)
                cached_input_tokens += int(u.get("cached_input_tokens", 0) or 0)
                cache_write_tokens += int(u.get("cache_write_input_tokens", 0) or 0)
                output_tokens += int(u.get("output_tokens", 0) or 0)
                reasoning_output_tokens += int(u.get("reasoning_output_tokens", 0) or 0)
            elif etype == "item.completed":
                item = ev.get("item") or {}
                itype = item.get("type", "")
                if itype == "mcp_tool_call":
                    tool_calls += 1
                    mcp_tool_calls += 1
                    tname = f"mcp:{item.get('tool') or item.get('name') or 'unknown'}"
                    tool_counts[tname] += 1
                    res_obj = item.get("result") or item.get("output") or ""
                    tool_bytes[tname] += len(json.dumps(res_obj)) if not isinstance(res_obj, str) else len(res_obj)
                elif itype == "command_execution":
                    tool_calls += 1
                    shell_calls += 1
                    tool_counts["shell"] += 1
                    out_s = item.get("aggregated_output") or item.get("output") or ""
                    tool_bytes["shell"] += len(out_s) if isinstance(out_s, str) else 0
                elif itype == "agent_message":
                    txt = item.get("text") or ""
                    if txt:
                        last_agent_msg = txt
            elif etype in ("error", "turn.failed"):
                errors.append(ev)

        final_text = ""
        if last_msg_path.exists():
            final_text = last_msg_path.read_text(encoding="utf-8", errors="replace").strip()
        if not final_text:
            final_text = last_agent_msg.strip()

        total_tokens = input_tokens + output_tokens
        uncached_input = max(0, input_tokens - cached_input_tokens)
        metrics = {
            "prompt_tokens": input_tokens,
            "cached_input_tokens": cached_input_tokens,
            "uncached_input_tokens": uncached_input,
            "cache_write_tokens": cache_write_tokens,
            "output_tokens": output_tokens,
            "reasoning_output_tokens": reasoning_output_tokens,
            "total_tokens": total_tokens,
            "turns": turns,
            "tool_calls": tool_calls,
            "treedb_tool_calls": mcp_tool_calls,
            "shell_calls": shell_calls,
            "wall_s": wall_s,
            "returncode": proc.returncode,
            "tool_counts": dict(tool_counts),
            "tool_bytes": dict(tool_bytes),
        }
        return {
            "model": model,
            "reasoning_effort": effort,
            "arm": arm,
            "final_text": final_text,
            "stderr_tail": proc.stderr[-800:] if proc.stderr else "",
            "errors": errors[:5],
            "metrics": metrics,
        }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--codex-bin", default=DEFAULT_CODEX_BIN)
    ap.add_argument("--model", default="gpt-6.2-sol")
    ap.add_argument("--effort", default="low")
    ap.add_argument("--suites", default="codescalebench,swebench_pro_hard,swe_polybench,locbench_v1")
    ap.add_argument("--arms", default="vanilla,treedb")
    ap.add_argument("--treedb-bin", default="/tmp/bench-bins/treedb-repo-mcp")
    ap.add_argument("--shared-idx-dir", default="/tmp/fast5_shared_idx")
    ap.add_argument("--work-dir", default="/tmp/codex_sol_low_work")
    ap.add_argument("--out", required=True)
    ap.add_argument("--concurrency", type=int, default=2)
    ap.add_argument("--sleep-between-tasks", type=float, default=3.0)
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--task-filter", default="")
    ap.add_argument("--timeout", type=int, default=240)
    ap.add_argument("--resume", action="store_true")
    args = ap.parse_args()

    suites = [s.strip() for s in args.suites.split(",") if s.strip()]
    arms = [a.strip() for a in args.arms.split(",") if a.strip()]
    manifest = json.loads(MANIFEST_PATH.read_text(encoding="utf-8"))
    tasks_by_suite = defaultdict(list)
    for t in manifest["tasks"]:
        if t["suite"] in suites:
            tasks_by_suite[t["suite"]].append(t)

    out_path = Path(args.out)
    work_dir = Path(args.work_dir)
    data = json.loads(out_path.read_text(encoding="utf-8")) if (args.resume and out_path.exists()) else {}
    prev_meta = data.get("meta") if isinstance(data, dict) else None
    if prev_meta:
        prev_model = prev_meta.get("model", "")
        prev_effort = prev_meta.get("reasoning_effort", "")
        if (prev_model and prev_model != args.model) or (prev_effort and prev_effort != args.effort):
            raise SystemExit(
                f"Cannot --resume {out_path}: saved experiment ({prev_model!r}, effort={prev_effort!r}) "
                f"does not match requested ({args.model!r}, effort={args.effort!r})"
            )
    data["meta"] = {
        "harness": "codex-cli",
        "model": args.model,
        "reasoning_effort": args.effort,
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }
    data.setdefault("suites", {})
    for s in suites:
        data["suites"].setdefault(s, {})
        for a in arms:
            data["suites"][s].setdefault(a, {})

    task_filters = [x.strip() for x in args.task_filter.split(",") if x.strip()]
    jobs = []
    for suite in suites:
        stasks = tasks_by_suite[suite][: args.limit] if args.limit else tasks_by_suite[suite]
        if task_filters:
            stasks = [t for t in stasks if any(f in t["task_id"] for f in task_filters)]
        for arm in arms:
            for t in stasks:
                if args.resume and t["task_id"] in data["suites"][suite][arm]:
                    continue
                jobs.append((suite, arm, t))

    validate_preflight([t for _, _, t in jobs])
    shared_idx_root = Path(args.shared_idx_dir)
    if any(arm == "treedb" for _, arm, _ in jobs):
        if not args.treedb_bin or not (Path(args.treedb_bin).exists() or shutil.which(args.treedb_bin)):
            raise SystemExit(f"Preflight failed: treedb binary not found: {args.treedb_bin!r}")
        shared_idx_root.mkdir(parents=True, exist_ok=True)
        seen_slugs = set()
        for _, arm, t in jobs:
            if arm != "treedb":
                continue
            slug = t["repo_slug"]
            if slug in seen_slugs:
                continue
            seen_slugs.add(slug)
            idx_dir = shared_idx_root / slug
            if not (idx_dir.exists() and any(idx_dir.iterdir())):
                repo_dir = REPOS_DIR / slug
                print(f"Syncing TreeDB index for {slug} -> {idx_dir}...", flush=True)
                subprocess.run(
                    [args.treedb_bin, "sync", "--repo", str(repo_dir), "--data-dir", str(idx_dir), "--no-github"],
                    check=True,
                )

    print(
        f"Running {len(jobs)} Codex trials ({args.model} effort={args.effort}, concurrency={args.concurrency})...",
        flush=True,
    )
    write_lock = threading.Lock()
    pace_lock = threading.Lock()
    last_start = [0.0]

    def exec_job(job):
        suite, arm, t = job
        if args.sleep_between_tasks > 0:
            with pace_lock:
                now = time.monotonic()
                if last_start[0] > 0:
                    w = args.sleep_between_tasks - (now - last_start[0])
                    if w > 0:
                        time.sleep(w)
                last_start[0] = time.monotonic()
        repo_dir = REPOS_DIR / t["repo_slug"]
        idx_dir = shared_idx_root / t["repo_slug"]
        prompt = build_codex_prompt(t, arm)
        res = run_codex_trial(
            args.codex_bin,
            args.model,
            args.effort,
            arm,
            repo_dir,
            prompt,
            treedb_bin=args.treedb_bin,
            idx_dir=idx_dir,
            timeout_s=args.timeout,
        )
        grade = (
            grade_csb(t, "", res["final_text"])
            if suite == "codescalebench"
            else grade_multifile(t, "", res["final_text"])
        )
        rec = {"task_id": t["task_id"], "repo": t["repo"], "metrics": res["metrics"], "grade": grade}
        tpath = work_dir / "trajectories" / suite / arm / f"{t['task_id'].replace('/', '__')}.json"
        tpath.parent.mkdir(parents=True, exist_ok=True)
        tpath.write_text(json.dumps({**res, "grade": grade, "task_id": t["task_id"]}, indent=2) + "\n", encoding="utf-8")
        return (suite, arm, rec)

    with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
        futs = {ex.submit(exec_job, j): j for j in jobs}
        done = 0
        for fut in concurrent.futures.as_completed(futs):
            job_suite, job_arm, job_task = futs[fut]
            done += 1
            try:
                suite, arm, rec = fut.result()
            except Exception as exc:
                print(
                    f"  [{done:2d}/{len(jobs)}] [codex-{args.effort}][{job_suite:17s}][{job_arm:7s}] "
                    f"{job_task['task_id'][:28]:28s} ERROR: {type(exc).__name__}: {exc}",
                    flush=True,
                )
                continue
            with write_lock:
                data["suites"][suite][arm][rec["task_id"]] = rec
                out_path.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
            g = rec["grade"]
            m = rec["metrics"]
            print(
                f"  [{done:2d}/{len(jobs)}] [codex-{args.effort}][{suite:17s}][{arm:7s}] {rec['task_id'][:28]:28s} "
                f"score={g['score']:.3f} pass={str(g['pass']):5s} frec={g['file_recall']:.2f} "
                f"tok={m['total_tokens']:6d} (mcp={m['treedb_tool_calls']:2d} sh={m['shell_calls']:2d}) "
                f"wall={m['wall_s']}s",
                flush=True,
            )

    out_path.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
    print(f"WROTE {out_path}", flush=True)


if __name__ == "__main__":
    main()
