#!/usr/bin/env python3
"""Martian-compatible deduplication, deterministic citation grounding, and dual-model LLM judge
for TreeDB Code Review Benchmarks (Wave 1C, #431).

Supports:
  - Strict JSON finding extraction from raw LLM text or structured responses.
  - Deterministic file/line citation grounding against git blobs at head_sha.
  - Candidate deduplication (prevents penalizing duplicate summary+inline findings).
  - Martian scoring profiles:
      * Strict: bug, security, concurrency, data, api
      * Core:   Strict + perf, test_gap
      * All:    Core + doc_defect, style, speculative
  - Metrics: Precision, Recall, F1, F0.5 (precision-weighted), Cross-File Bug Recall,
    Clean-PR False-Positive Rate, Stale-Rule False-Positive Rate (arm5),
    Grounded Citation Rate, Mean Tokens/PR, Tokens per True Positive Caught,
    and dual-judge agreement (% agreement & Cohen's kappa).
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import math
import os
import re
import subprocess
import sys
import tempfile
from collections import defaultdict
from pathlib import Path
from typing import Any, Callable

STRICT_CATEGORIES = {"bug", "security", "concurrency", "data", "api"}
CORE_CATEGORIES = STRICT_CATEGORIES | {"perf", "test_gap"}
ALL_CATEGORIES = CORE_CATEGORIES | {"doc_defect", "style", "speculative"}
VALID_SEVERITIES = {"critical", "high", "medium", "low"}

PROFILE_CATEGORIES = {
    "strict": STRICT_CATEGORIES,
    "core": CORE_CATEGORIES,
    "all": ALL_CATEGORIES,
}

CROSS_FILE_HINTS = (
    "caller",
    "callee",
    "across",
    "other file",
    "untouched",
    "downstream",
    "upstream",
    "cross-file",
    "cross file",
    "contract",
    "interface",
    "invariant",
)


_CATEGORY_ALIASES: dict[str, str] = {
    "correctness": "bug",
    "logic": "bug",
    "runtime": "bug",
    "defect": "bug",
    "crash": "bug",
    "performance": "perf",
    "latency": "perf",
    "memory": "perf",
    "allocation": "perf",
    "testing": "test_gap",
    "test": "test_gap",
    "missing_test": "test_gap",
    "missing_test_predicted_fail": "test_gap",
    "missing_boundary_test": "test_gap",
    "doc": "doc_defect",
    "docs": "doc_defect",
    "documentation": "doc_defect",
    "comment": "doc_defect",
}


def has_usable_category(raw: str) -> bool:
    """Return True when `raw` matches a known canonical category or alias."""
    c = (raw or "").strip().lower().replace("-", "_").replace(" ", "_")
    return bool(c) and (c in ALL_CATEGORIES or c in _CATEGORY_ALIASES)


def normalize_category(raw: str) -> str:
    c = (raw or "").strip().lower().replace("-", "_").replace(" ", "_")
    if c in ALL_CATEGORIES:
        return c
    if c in _CATEGORY_ALIASES:
        return _CATEGORY_ALIASES[c]
    return "bug"


def normalize_severity(raw: str) -> str:
    s = (raw or "").strip().lower()
    if s in VALID_SEVERITIES:
        return s
    if s in {"p0", "blocker", "sev0"}:
        return "critical"
    if s in {"p1", "major", "sev1"}:
        return "high"
    if s in {"p2", "moderate", "sev2"}:
        return "medium"
    return "low"


def extract_json_object(raw_text: str) -> dict[str, Any]:
    """Extract the first valid JSON object from raw LLM output (handles fenced code blocks)."""
    text = (raw_text or "").strip()
    if not text:
        return {"summary": "", "findings": [], "_parse_error": True}
    # Strip markdown fences if present.
    fence = re.search(r"```(?:json)?\s*(\{.*?\})\s*```", text, re.DOTALL)
    if fence:
        try:
            obj = json.loads(fence.group(1))
            if isinstance(obj, dict):
                return obj
        except json.JSONDecodeError:
            pass
    # Direct parse.
    try:
        obj = json.loads(text)
        if isinstance(obj, dict):
            return obj
    except json.JSONDecodeError:
        pass
    # Balanced-brace scan from last '{' or first '{'.
    start = text.find("{")
    end = text.rfind("}")
    if start != -1 and end > start:
        try:
            obj = json.loads(text[start : end + 1])
            if isinstance(obj, dict):
                return obj
        except json.JSONDecodeError:
            pass
    return {"summary": text[:500], "findings": [], "_parse_error": True}


def normalize_rel_path(raw: str) -> str:
    """Normalize a repo-relative path without stripping leading dots on dotfiles (e.g. `.github/...`)."""
    p = (raw or "").strip()
    while p.startswith("./"):
        p = p[2:]
    while p.startswith("/"):
        p = p[1:]
    return p


def _parse_strict_line(raw: Any) -> int:
    if type(raw) is int:
        return max(0, raw)
    if isinstance(raw, str) and raw.strip().isdigit():
        return int(raw.strip())
    return 0


def validate_findings_structure(payload: dict[str, Any]) -> bool:
    """Return True only when payload['findings'] is a list of valid finding dicts."""
    raw_list = payload.get("findings")
    if not isinstance(raw_list, list):
        return False
    for item in raw_list:
        if not isinstance(item, dict):
            return False
        title = str(item.get("title") or "").strip()
        expl = str(item.get("explanation") or item.get("body") or item.get("comment") or "").strip()
        if not title and not expl:
            return False
    return True


def normalize_findings(payload: dict[str, Any]) -> list[dict[str, Any]]:
    raw_list = payload.get("findings")
    if not isinstance(raw_list, list):
        return []
    out: list[dict[str, Any]] = []
    for item in raw_list:
        if not isinstance(item, dict):
            continue
        fpath = normalize_rel_path(str(item.get("file") or item.get("path") or ""))
        line = _parse_strict_line(item.get("line"))
        title = str(item.get("title") or "").strip()
        expl = str(item.get("explanation") or item.get("body") or item.get("comment") or "").strip()
        if not title and not expl:
            continue
        ev_syms = item.get("evidence_symbols")
        if not isinstance(ev_syms, list):
            ev_syms = []
        raw_cat = str(item.get("category") or "")
        if isinstance(item.get("category_explicit"), bool):
            cat_explicit = item["category_explicit"]
        else:
            cat_explicit = has_usable_category(raw_cat)
        out.append(
            {
                "file": fpath,
                "line": max(0, line),
                "severity": normalize_severity(str(item.get("severity") or "medium")),
                "category": normalize_category(raw_cat),
                "category_explicit": cat_explicit,
                "title": title,
                "explanation": expl,
                "evidence_symbols": [str(s) for s in ev_syms if s],
            }
        )
    return out


def verify_citations_at_commit(
    repo_dir: Path | None,
    head_sha: str,
    findings: list[dict[str, Any]],
    file_line_counts: dict[str, int] | None = None,
) -> dict[str, Any]:
    """Deterministically verify cited file paths and line numbers at head_sha."""
    if not findings:
        return {
            "total_findings": 0,
            "grounded_count": 0,
            "hallucinated_path_count": 0,
            "out_of_range_line_count": 0,
            "grounded_citation_rate": 1.0,
            "details": [],
        }

    cache: dict[str, int | None] = {}
    if file_line_counts is not None:
        for k, v in file_line_counts.items():
            cache[normalize_rel_path(k)] = v

    def get_line_count(path: str) -> int | None:
        norm = normalize_rel_path(path)
        if norm in cache:
            return cache[norm]
        if repo_dir is None or not head_sha:
            return None
        kind_proc = subprocess.run(
            ["git", "-C", str(repo_dir), "cat-file", "-t", f"{head_sha}:{norm}"],
            capture_output=True,
            text=True,
            check=False,
        )
        if kind_proc.returncode != 0 or kind_proc.stdout.strip() != "blob":
            cache[norm] = None
            return None
        proc = subprocess.run(
            ["git", "-C", str(repo_dir), "show", f"{head_sha}:{norm}"],
            capture_output=True,
            check=False,
        )
        if proc.returncode != 0:
            cache[norm] = None
            return None
        cnt = proc.stdout.count(b"\n") + (0 if proc.stdout.endswith(b"\n") or not proc.stdout else 1)
        cache[norm] = cnt
        return cnt

    grounded = 0
    hallucinated_paths = 0
    out_of_range = 0
    details: list[dict[str, Any]] = []
    for f in findings:
        path = f.get("file") or ""
        line = int(f.get("line") or 0)
        if not path:
            hallucinated_paths += 1
            details.append({"file": path, "line": line, "grounded": False, "reason": "missing_path"})
            continue
        max_lines = get_line_count(path)
        if max_lines is None:
            hallucinated_paths += 1
            details.append({"file": path, "line": line, "grounded": False, "reason": "path_not_found"})
            continue
        if line <= 0 or line > max_lines:
            out_of_range += 1
            details.append(
                {
                    "file": path,
                    "line": line,
                    "grounded": False,
                    "reason": f"line_out_of_range(max={max_lines})",
                }
            )
            continue
        grounded += 1
        details.append({"file": path, "line": line, "grounded": True, "reason": "ok"})

    total = len(findings)
    return {
        "total_findings": total,
        "grounded_count": grounded,
        "hallucinated_path_count": hallucinated_paths,
        "out_of_range_line_count": out_of_range,
        "grounded_citation_rate": round(grounded / total, 4) if total else 1.0,
        "details": details,
    }


def _token_set(text: str) -> set[str]:
    return {w for w in re.findall(r"[a-z0-9_]{3,}", (text or "").lower())}


def dedup_findings(findings: list[dict[str, Any]], line_window: int = 12) -> list[dict[str, Any]]:
    """Collapse duplicate findings targeting the same file/line window & underlying issue."""
    if len(findings) <= 1:
        return list(findings)
    deduped: list[dict[str, Any]] = []
    for cand in findings:
        cand_toks = _token_set(f"{cand.get('title','')} {cand.get('explanation','')}")
        merged = False
        for existing in deduped:
            same_file = (cand.get("file") or "") == (existing.get("file") or "")
            line_dist = abs(int(cand.get("line") or 0) - int(existing.get("line") or 0))
            ex_toks = _token_set(f"{existing.get('title','')} {existing.get('explanation','')}")
            inter = len(cand_toks & ex_toks)
            union = max(1, len(cand_toks | ex_toks))
            jacc = inter / union
            if same_file and ((line_dist <= line_window and jacc >= 0.35) or jacc >= 0.72):
                # Keep higher severity and combine explanation if distinct.
                sev_rank = {"critical": 4, "high": 3, "medium": 2, "low": 1}
                if sev_rank.get(cand.get("severity", "low"), 1) > sev_rank.get(
                    existing.get("severity", "low"), 1
                ):
                    existing["severity"] = cand["severity"]
                merged = True
                break
        if not merged:
            deduped.append(dict(cand))
    return deduped


def is_cross_file_golden(golden: dict[str, Any]) -> bool:
    if isinstance(golden.get("cross_file"), bool):
        return bool(golden["cross_file"])
    txt = str(golden.get("comment") or "").lower()
    return any(h in txt for h in CROSS_FILE_HINTS)


def f_beta(precision: float, recall: float, beta: float = 1.0) -> float:
    if precision <= 0.0 and recall <= 0.0:
        return 0.0
    b2 = beta * beta
    denom = b2 * precision + recall
    if denom <= 0.0:
        return 0.0
    return round((1.0 + b2) * precision * recall / denom, 4)


def build_judge_prompt(
    pr_title: str,
    golden_comments: list[dict[str, Any]],
    candidate_findings: list[dict[str, Any]],
) -> str:
    g_lines = [
        f"G{i}: [{g.get('severity','Medium')}/{g.get('category','bug')}] {g.get('comment','')}"
        for i, g in enumerate(golden_comments)
    ]
    c_lines = [
        f"C{j}: [{c.get('severity','medium')}/{c.get('category','bug')}] "
        f"{c.get('file','')}:{c.get('line',0)} — {c.get('title','')}: {c.get('explanation','')}"
        for j, c in enumerate(candidate_findings)
    ]
    return (
        "You are an impartial code-review benchmark judge (Martian Code Review Bench protocol).\n"
        "Determine which candidate findings describe the SAME underlying code defect as each golden comment.\n"
        "Different wording is fine; only the technical substance matters.\n"
        "HARD CONSTRAINT: Strict 1-to-1 matching — every `golden_idx` and every `candidate_idx` may appear\n"
        "AT MOST ONCE across `matches`. If one candidate finding covers multiple golden comments (or vice versa),\n"
        "emit ONLY the single strongest match pair and do NOT reuse any index.\n"
        "Also mark `false_positive_candidates`: candidate indices that do NOT correspond to any genuine defect in this PR.\n\n"
        f"PR Title: {pr_title}\n\n"
        "Golden Comments:\n"
        + ("\n".join(g_lines) if g_lines else "(none — clean PR)")
        + "\n\nCandidate Findings:\n"
        + ("\n".join(c_lines) if c_lines else "(none)")
        + "\n\nReply ONLY with valid JSON:\n"
        '{"matches": [{"golden_idx": 0, "candidate_idx": 0, "reason": "..."}], "valid_extra_candidates": []}\n'
    )


def lexical_fallback_matcher(
    golden_comments: list[dict[str, Any]],
    candidate_findings: list[dict[str, Any]],
) -> list[tuple[int, int]]:
    """Deterministic greedy 1-to-1 matcher used only for offline unit tests / dry-runs."""
    scored: list[tuple[float, int, int]] = []
    for gi, g in enumerate(golden_comments):
        gt = _token_set(str(g.get("comment") or ""))
        if not gt:
            continue
        for ci, c in enumerate(candidate_findings):
            ct = _token_set(f"{c.get('file','')} {c.get('title','')} {c.get('explanation','')}")
            if not ct:
                continue
            overlap = len(gt & ct) / max(1, min(len(gt), len(ct)))
            if overlap >= 0.35:
                scored.append((overlap, gi, ci))
    scored.sort(reverse=True)
    used_g: set[int] = set()
    used_c: set[int] = set()
    matches: list[tuple[int, int]] = []
    for _, gi, ci in scored:
        if gi not in used_g and ci not in used_c:
            used_g.add(gi)
            used_c.add(ci)
            matches.append((gi, ci))
    return matches


def _invoke_cli_judge_raw(
    backend: str,
    model: str,
    prompt: str,
    td_path: Path,
    env: dict[str, str],
) -> str:
    empty_cwd = td_path / "empty_cwd"
    empty_cwd.mkdir(parents=True, exist_ok=True)
    if backend == "agy":
        real_home = Path(os.environ.get("HOME") or str(Path.home()))
        sandbox_home = td_path / "agy_home"
        cfg_dir = sandbox_home / ".gemini" / "config"
        cfg_dir.mkdir(parents=True, exist_ok=True)
        real_cli = real_home / ".gemini" / "antigravity-cli"
        cli_link = sandbox_home / ".gemini" / "antigravity-cli"
        if real_cli.exists() and not cli_link.exists():
            cli_link.symlink_to(real_cli)
        real_lib = real_home / "Library"
        lib_link = sandbox_home / "Library"
        if real_lib.is_dir() and not lib_link.exists():
            lib_link.symlink_to(real_lib)
        (cfg_dir / "mcp_config.json").write_text('{"mcpServers":{}}', encoding="utf-8")
        run_env = dict(env, HOME=str(sandbox_home))
        cmd = [
            "agy",
            "-p",
            prompt,
            "--output-format",
            "json",
            "--disable-slash-commands",
            "--sandbox",
            "--dangerously-skip-permissions",
        ]
        if model:
            cmd.extend(["--model", model])
        proc = subprocess.run(
            cmd,
            cwd=str(empty_cwd),
            env=run_env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=120,
            check=True,
        )
        outer = json.loads(proc.stdout)
        if outer.get("status") != "SUCCESS":
            raise RuntimeError(f"agy judge failed: {outer.get('error') or outer.get('status')}")
        return str(outer.get("response") or "")
    if backend == "claude":
        empty_mcp = td_path / "empty_mcp.json"
        empty_mcp.write_text('{"mcpServers":{}}', encoding="utf-8")
        effective_model = model or "claude-sonnet-5-5"
        cmd = [
            "claude",
            "-p",
            prompt,
            "--output-format",
            "json",
            "--tools",
            "",
            "--max-turns",
            "1",
            "--model",
            effective_model,
            "--setting-sources",
            "",
            "--mcp-config",
            str(empty_mcp),
            "--strict-mcp-config",
            "--disallowedTools",
            "Bash,Read,Edit,Write,Glob,Grep,WebFetch,WebSearch",
        ]
        proc = subprocess.run(
            cmd,
            cwd=str(empty_cwd),
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=120,
            check=True,
        )
        outer = json.loads(proc.stdout)
        if outer.get("is_error"):
            raise RuntimeError(f"claude judge failed: {outer.get('result')}")
        return str(outer.get("result") or "")
    raise ValueError(f"unsupported judge backend: {backend}")


def cli_judge_fn(
    backend: str,
    model: str = "",
    max_retries: int = 2,
) -> Callable[[str, list[dict[str, Any]], list[dict[str, Any]]], list[tuple[int, int]]]:
    """Return a judge callable backed by `agy -p` or `claude -p` with strict 1-to-1 repair retries."""

    def _judge(
        pr_title: str,
        golden_comments: list[dict[str, Any]],
        candidate_findings: list[dict[str, Any]],
    ) -> list[tuple[int, int]]:
        if not golden_comments or not candidate_findings:
            return []
        base_prompt = build_judge_prompt(pr_title, golden_comments, candidate_findings)
        env = dict(os.environ)
        for secret_key in ("GITHUB_TOKEN", "GH_TOKEN"):
            env.pop(secret_key, None)
        last_err: ValueError | None = None
        prompt = base_prompt
        with tempfile.TemporaryDirectory(prefix="rev_judge_") as td:
            td_path = Path(td)
            for attempt in range(max(0, int(max_retries)) + 1):
                raw_reply = _invoke_cli_judge_raw(backend, model, prompt, td_path, env)
                try:
                    return parse_judge_matches(raw_reply, len(golden_comments), len(candidate_findings))
                except ValueError as exc:
                    last_err = exc
                    if attempt >= max(0, int(max_retries)):
                        raise
                    prompt = (
                        f"{base_prompt}\n"
                        f"CORRECTION REQUIRED (attempt {attempt + 2}): Your previous JSON output was rejected "
                        f"with error: `{exc}`.\n"
                        f"Remember: every `golden_idx` (0..{len(golden_comments) - 1}) and every "
                        f"`candidate_idx` (0..{len(candidate_findings) - 1}) must be a strict integer appearing "
                        "AT MOST ONCE across `matches`. Return ONLY corrected valid JSON.\n"
                    )
        assert last_err is not None
        raise last_err

    return _judge


def parse_judge_matches(
    raw_reply: str,
    n_goldens: int,
    n_candidates: int,
) -> list[tuple[int, int]]:
    """Parse and strictly validate a judge JSON reply; raises ValueError on malformed output."""
    parsed = extract_json_object(raw_reply)
    if parsed.get("_parse_error") or not isinstance(parsed.get("matches"), list):
        raise ValueError(f"malformed judge response (expected JSON with 'matches' list): {raw_reply[:240]!r}")
    used_g: set[int] = set()
    used_c: set[int] = set()
    matches: list[tuple[int, int]] = []
    for m in parsed["matches"]:
        if not isinstance(m, dict):
            raise ValueError(f"malformed judge match entry: {m!r}")
        gi_raw = m.get("golden_idx")
        ci_raw = m.get("candidate_idx")
        if type(gi_raw) is not int or type(ci_raw) is not int:
            raise ValueError(f"judge match indices must be integers: {m!r}")
        gi, ci = gi_raw, ci_raw
        if not (0 <= gi < n_goldens and 0 <= ci < n_candidates):
            raise ValueError(
                f"out-of-range judge match indices ({gi}, {ci}) for {n_goldens} goldens / {n_candidates} candidates"
            )
        if gi in used_g or ci in used_c:
            raise ValueError(f"duplicate judge match endpoint ({gi}, {ci})")
        used_g.add(gi)
        used_c.add(ci)
        matches.append((gi, ci))
    return matches


def cohens_kappa(labels_a: list[bool], labels_b: list[bool]) -> dict[str, float]:
    """Compute observed agreement and Cohen's kappa across two binary judge vectors."""
    n = min(len(labels_a), len(labels_b))
    if n == 0:
        return {"n": 0, "agreement": 1.0, "kappa": 1.0}
    tp = sum(1 for a, b in zip(labels_a[:n], labels_b[:n]) if a and b)
    tn = sum(1 for a, b in zip(labels_a[:n], labels_b[:n]) if not a and not b)
    fp = sum(1 for a, b in zip(labels_a[:n], labels_b[:n]) if not a and b)
    fn = sum(1 for a, b in zip(labels_a[:n], labels_b[:n]) if a and not b)
    po = (tp + tn) / n
    pa_yes = (tp + fn) / n
    pb_yes = (tp + fp) / n
    pe = pa_yes * pb_yes + (1.0 - pa_yes) * (1.0 - pb_yes)
    if abs(1.0 - pe) < 1e-12:
        kappa = 1.0 if abs(1.0 - po) < 1e-12 else 0.0
    else:
        kappa = (po - pe) / (1.0 - pe)
    return {"n": n, "agreement": round(po, 4), "kappa": round(kappa, 4)}


def score_arm_trials(
    trials: list[dict[str, Any]],
    judge_fn: Callable[[str, list[dict[str, Any]], list[dict[str, Any]]], list[tuple[int, int]]],
    profile: str = "core",
    concurrency: int = 1,
) -> dict[str, Any]:
    """Score one arm's trials under a Martian profile ('strict', 'core', or 'all').

    Clean control PRs (is_clean=True) are tracked separately in Clean-PR False-Positive Rate
    so bug-bearing PR precision is not confounded by the ratio of clean controls in the slice.
    """
    allowed = PROFILE_CATEGORIES[profile.lower()]
    total_goldens = 0
    matched_goldens = 0
    total_cross_file_goldens = 0
    matched_cross_file_goldens = 0
    total_bug_pr_candidates = 0
    matched_bug_pr_candidates = 0

    clean_prs_total = 0
    clean_prs_with_fp = 0
    stale_rules_total = 0
    stale_rules_triggered = 0
    valid_trials = 0
    failed_trials = 0

    total_tokens = 0
    total_turns = 0
    total_wall_s = 0.0
    grounded_findings = 0
    total_findings_for_grounding = 0
    golden_hit_vector: list[bool] = []
    per_task: list[dict[str, Any]] = []

    prepared: list[tuple[int, dict[str, Any], list[dict[str, Any]], list[dict[str, Any]]]] = []
    judge_jobs: list[tuple[int, str, list[dict[str, Any]], list[dict[str, Any]]]] = []
    for idx, tr in enumerate(trials):
        task = tr.get("task") or {}
        if tr.get("ok") is False:
            prepared.append((idx, tr, [], []))
            continue
        is_clean = bool(task.get("is_clean", False))
        goldens_all = task.get("golden_comments") or []
        goldens = [
            g for g in goldens_all if normalize_category(str(g.get("category") or "bug")) in allowed
        ]
        raw_cands = [
            c
            for c in (tr.get("findings") or [])
            if normalize_category(str(c.get("category") or "bug")) in allowed
        ]
        cands = dedup_findings(raw_cands)
        prepared.append((idx, tr, goldens, cands))
        if not is_clean and goldens and cands:
            judge_jobs.append((idx, str(task.get("pr_title") or task.get("task_id") or ""), goldens, cands))

    matches_by_idx: dict[int, list[tuple[int, int]]] = {}
    workers = max(1, int(concurrency or 1))
    if workers > 1 and len(judge_jobs) > 1:
        with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
            futs = {
                pool.submit(judge_fn, title, g_list, c_list): idx
                for idx, title, g_list, c_list in judge_jobs
            }
            try:
                for fut in concurrent.futures.as_completed(futs):
                    matches_by_idx[futs[fut]] = fut.result()
            except Exception:
                for pending in futs:
                    pending.cancel()
                raise
    else:
        for idx, title, g_list, c_list in judge_jobs:
            matches_by_idx[idx] = judge_fn(title, g_list, c_list)

    for idx, tr, goldens, cands in prepared:
        task = tr.get("task") or {}
        if tr.get("ok") is False:
            failed_trials += 1
            per_task.append(
                {
                    "task_id": task.get("task_id"),
                    "ok": False,
                    "error": tr.get("error", "backend trial failed"),
                }
            )
            continue
        valid_trials += 1
        is_clean = bool(task.get("is_clean", False))
        total_tokens += int(tr.get("total_tokens") or 0)
        total_turns += int(tr.get("num_turns") or 0)
        total_wall_s += float(tr.get("wall_seconds") or 0.0)

        cit = tr.get("citation_check") or {}
        grounded_findings += int(cit.get("grounded_count") or 0)
        total_findings_for_grounding += int(cit.get("total_findings") or 0)

        stale_rules = [m for m in (task.get("memories") or []) if m.get("stale_expected")]

        def _count_stale_fps(unmatched_cands: list[dict[str, Any]]) -> int:
            hits = 0
            for sr in stale_rules:
                sr_body_toks = _token_set(str(sr.get("body") or ""))
                sr_all_toks = _token_set(f"{sr.get('title','')} {sr.get('body','')}")
                linked = {normalize_rel_path(p) for p in (sr.get("linked_paths") or []) if p}
                matched_sr = False
                for c in unmatched_cands:
                    c_file = normalize_rel_path(str(c.get("file") or ""))
                    if linked and c_file and c_file not in linked:
                        continue
                    c_toks = _token_set(f"{c.get('title','')} {c.get('explanation','')}")
                    if not c_toks:
                        continue
                    # Require strong body-token overlap (not just title terminology) to avoid
                    # false attribution when a finding shares generic words with a stale title.
                    ref_toks = sr_body_toks if len(sr_body_toks) >= 3 else sr_all_toks
                    if not ref_toks:
                        continue
                    overlap = len(ref_toks & c_toks) / max(1, min(len(ref_toks), len(c_toks)))
                    if overlap >= 0.50:
                        matched_sr = True
                        break
                if matched_sr:
                    hits += 1
            return hits

        if is_clean:
            if stale_rules:
                stale_rules_total += len(stale_rules)
                stale_rules_triggered += _count_stale_fps(cands)
            clean_prs_total += 1
            if len(cands) > 0:
                clean_prs_with_fp += 1
            per_task.append(
                {
                    "task_id": task.get("task_id"),
                    "is_clean": True,
                    "candidates": len(cands),
                    "clean_fp": len(cands) > 0,
                }
            )
            continue

        matches = matches_by_idx.get(idx, [])
        matched_g_set = {gi for gi, _ in matches}
        matched_c_set = {ci for _, ci in matches}
        if stale_rules:
            stale_rules_total += len(stale_rules)
            unmatched_cands = [c for ci, c in enumerate(cands) if ci not in matched_c_set]
            stale_rules_triggered += _count_stale_fps(unmatched_cands)

        for gi, g in enumerate(goldens):
            hit = gi in matched_g_set
            golden_hit_vector.append(hit)
            total_goldens += 1
            if hit:
                matched_goldens += 1
            if is_cross_file_golden(g):
                total_cross_file_goldens += 1
                if hit:
                    matched_cross_file_goldens += 1

        total_bug_pr_candidates += len(cands)
        matched_bug_pr_candidates += len(matched_c_set)
        per_task.append(
            {
                "task_id": task.get("task_id"),
                "is_clean": False,
                "goldens": len(goldens),
                "candidates": len(cands),
                "matched": len(matched_g_set),
                "matches": [{"golden_idx": gi, "candidate_idx": ci} for gi, ci in matches],
            }
        )

    precision = round(matched_bug_pr_candidates / total_bug_pr_candidates, 4) if total_bug_pr_candidates else 0.0
    recall = round(matched_goldens / total_goldens, 4) if total_goldens else 0.0
    cross_recall = (
        round(matched_cross_file_goldens / total_cross_file_goldens, 4)
        if total_cross_file_goldens
        else 0.0
    )
    clean_fp_rate = round(clean_prs_with_fp / clean_prs_total, 4) if clean_prs_total else 0.0
    stale_fp_rate = round(stale_rules_triggered / stale_rules_total, 4) if stale_rules_total else 0.0
    grounded_rate = (
        round(grounded_findings / total_findings_for_grounding, 4)
        if total_findings_for_grounding
        else 1.0
    )
    n_trials = valid_trials
    mean_tokens = round(total_tokens / n_trials, 1) if n_trials else 0.0
    tokens_per_tp = round(total_tokens / matched_goldens, 1) if matched_goldens > 0 else 0.0

    return {
        "profile": profile,
        "trials": len(trials),
        "valid_trials": valid_trials,
        "failed_trials": failed_trials,
        "bug_pr_goldens": total_goldens,
        "matched_goldens": matched_goldens,
        "bug_pr_candidates": total_bug_pr_candidates,
        "precision": precision,
        "recall": recall,
        "f1": f_beta(precision, recall, 1.0),
        "f0_5": f_beta(precision, recall, 0.5),
        "cross_file_goldens": total_cross_file_goldens,
        "cross_file_recall": cross_recall,
        "clean_prs_total": clean_prs_total,
        "clean_prs_with_fp": clean_prs_with_fp,
        "clean_pr_fp_rate": clean_fp_rate,
        "stale_rules_total": stale_rules_total,
        "stale_rules_triggered": stale_rules_triggered,
        "stale_rule_fp_rate": stale_fp_rate,
        "grounded_citation_rate": grounded_rate,
        "mean_tokens_per_pr": mean_tokens,
        "tokens_per_tp_caught": tokens_per_tp,
        "mean_turns": round(total_turns / n_trials, 2) if n_trials else 0.0,
        "mean_wall_seconds": round(total_wall_s / n_trials, 2) if n_trials else 0.0,
        "golden_hit_vector": golden_hit_vector,
        "per_task": per_task,
    }


def score_multi_judge(
    trials: list[dict[str, Any]],
    judges: dict[str, Callable[[str, list[dict[str, Any]], list[dict[str, Any]]], list[tuple[int, int]]]],
    profiles: list[str] | None = None,
    concurrency: int = 1,
) -> dict[str, Any]:
    profs = profiles or ["strict", "core", "all"]
    by_judge: dict[str, dict[str, Any]] = {}
    judge_errors: dict[str, str] = {}
    for jname, jfn in judges.items():
        by_judge[jname] = {}
        try:
            for prof in profs:
                by_judge[jname][prof] = score_arm_trials(trials, jfn, profile=prof, concurrency=concurrency)
        except Exception as exc:
            judge_errors[jname] = str(exc)

    agreement: dict[str, Any] = {}
    ok_judges = [j for j in judges.keys() if j not in judge_errors]
    if len(ok_judges) >= 2:
        ja, jb = ok_judges[0], ok_judges[1]
        for prof in profs:
            va = by_judge[ja][prof]["golden_hit_vector"]
            vb = by_judge[jb][prof]["golden_hit_vector"]
            agreement[prof] = {
                "judges": [ja, jb],
                **cohens_kappa(va, vb),
            }

    # Strip large hit vectors from final serialized summary.
    for jname in by_judge:
        for prof in by_judge[jname]:
            by_judge[jname][prof].pop("golden_hit_vector", None)

    out: dict[str, Any] = {"by_judge": by_judge, "judge_agreement": agreement}
    if judge_errors:
        out["judge_errors"] = judge_errors
    return out


def parse_judge_models(raw: str) -> dict[str, str]:
    """Parse comma-separated `backend=model` overrides for multi-model judging."""
    out: dict[str, str] = {}
    for part in (raw or "").split(","):
        part = part.strip()
        if not part or "=" not in part:
            continue
        k, v = part.split("=", 1)
        k, v = k.strip(), v.strip()
        if k and v:
            out[k] = v
    return out


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Score code-review benchmark trials using Martian-compatible dual-model judging.")
    p.add_argument("--input", required=True, help="Raw trial results JSON from run_review_eval.py")
    p.add_argument("--judge-backends", default="agy,claude", help="Comma-separated judge backends (agy,claude,lexical)")
    p.add_argument(
        "--judge-models",
        default="agy=gemini-4-carbon-medium,claude=claude-sonnet-5-5",
        help="Comma-separated backend=model overrides (e.g. agy=gemini-4-carbon-medium,claude=claude-sonnet-5-5)",
    )
    p.add_argument("--profiles", default="strict,core,all")
    p.add_argument("--concurrency", type=int, default=4, help="Parallel judge worker threads per arm/profile")
    p.add_argument("--out", default="", help="Output scored JSON path")
    return p.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    data = json.loads(Path(args.input).read_text(encoding="utf-8"))
    arms: dict[str, list[dict[str, Any]]] = data.get("arms") or {}
    model_map = parse_judge_models(args.judge_models)
    judges: dict[str, Callable[..., list[tuple[int, int]]]] = {}
    for raw_b in args.judge_backends.split(","):
        b = raw_b.strip()
        if not b:
            continue
        if b == "lexical":
            judges[b] = lambda _t, g, c: lexical_fallback_matcher(g, c)
        else:
            judges[b] = cli_judge_fn(b, model=model_map.get(b, ""))
    profs = [p.strip().lower() for p in args.profiles.split(",") if p.strip()]
    scored = {
        arm: score_multi_judge(trials, judges, profiles=profs, concurrency=args.concurrency)
        for arm, trials in arms.items()
    }
    out_obj = {"input": args.input, "judge_backends": list(judges.keys()), "scores": scored}
    text = json.dumps(out_obj, indent=2) + "\n"
    if args.out:
        out_path = Path(args.out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        tmp_path = out_path.with_name(f".{out_path.name}.tmp.{os.getpid()}")
        tmp_path.write_text(text, encoding="utf-8")
        os.replace(tmp_path, out_path)
    else:
        print(text)
    if any(arm_res.get("judge_errors") for arm_res in scored.values()):
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
