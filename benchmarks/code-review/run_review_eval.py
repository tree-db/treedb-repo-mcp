#!/usr/bin/env python3
"""Multi-Arm LLM Code Review Evaluation Runner (Wave 1C, #431).

Runs controlled paired evaluations across:
  - arm0_diff_only             : PR diff + title/body only (no repo tools)
  - arm1_vanilla_agent         : Standard read-only repo agent (git/grep/read_file)
  - arm2_treedb_base           : treedb-repo-mcp (--profile=code, ref=<head_sha>), no review skill
  - arm3_treedb_skill          : treedb-repo-mcp (--profile=code, ref=<head_sha>) + code-review skill
  - arm4_treedb_review_v2      : Upgraded treedb-repo-mcp (--profile=review, review_context) + skill
  - arm5_review_memory         : Memory-drift ablation comparing static CLAUDE.md vs TreeDB [STALE CODE]
  - arm6_layered_ci_complement : Multi-pass Pass 1/2/3 layered CI-complement review (zero test execution)
  - arm7_with_go_vet           : arm6 plus opt-in read-only go vet / StaticAnalyzer diagnostics

Supports multi-harness backends (`agy`, `claude`, `codex`) with exact CLI/API token accounting,
isolated per-trial read-only checkouts verified by zero-leakage assertions, Harbor ATIF-v1.6
trajectory logging, and incremental `--resume` caching.
"""

from __future__ import annotations

import argparse
import concurrent.futures
from decimal import Decimal, InvalidOperation, ROUND_HALF_UP
import hashlib
import json
import math
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
import uuid
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import judge as jg  # noqa: E402

OUTPUT_SCHEMA_INSTRUCTIONS = """Return ONLY a single valid JSON object (no markdown prose outside the JSON):
{
  "summary": "1-2 sentence review summary",
  "findings": [
    {
      "file": "repo/relative/path.go",
      "line": 42,
      "severity": "Critical|High|Medium|Low",
      "category": "bug|security|concurrency|data|api|perf|test_gap|doc_defect|style",
      "title": "Concise defect title",
      "explanation": "Concrete failure mechanism and impact verified in code",
      "evidence_symbols": ["SymbolName"]
    }
  ]
}
If there are no genuine bugs or material defects in this PR, return `"findings": []` (do NOT invent nitpicks or speculative issues)."""

LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS = """Return ONLY a single valid JSON object (no markdown prose outside the JSON):
{
  "summary": "1-2 sentence review summary",
  "findings": [
    {
      "file": "repo/relative/path.go",
      "line": 42,
      "severity": "Critical|High|Medium|Low",
      "category": "bug|security|concurrency|data|api|perf|test_gap|doc_defect|style|MISSING_TEST_PREDICTED_FAIL",
      "title": "Concise defect title",
      "explanation": "Concrete failure mechanism and impact verified in code",
      "evidence_symbols": ["SymbolName"]
    }
  ],
  "pass1": {
    "change_layers": ["layer name: concise before->after summary"],
    "layers_total": 1,
    "layers_covered": 1,
    "claim_ledger": ["concrete PR claim checked against code"],
    "claims_total": 1,
    "claims_covered": 1
  },
  "pass2": {
    "failure_modes_checked": ["failure_containment", "liveness", "crash_replay", "claim_mismatch", "test_audit"],
    "tokens": 0
  },
  "pass3": {
    "draft_findings": 0,
    "kept_findings": 0,
    "disproved_findings": 0,
    "false_positive_drafts": 0,
    "false_positive_kept": 0,
    "true_positive_drafts": 0,
    "true_positive_kept": 0,
    "defender_skipped": true
  }
}
The `pass1`, `pass2`, and `pass3` telemetry objects are optional structured records for layered qualification scoring; omit or set `tokens` to 0 if unknown. In `pass1`, populate `layers_total`/`layers_covered` and `claims_total`/`claims_covered` as integer counts matching the non-empty structured entries in `change_layers` and `claim_ledger` (use `0` when empty or unknown). When Pass 3 Defender evaluates draft findings, populate `false_positive_drafts`, `false_positive_kept`, `true_positive_drafts`, and `true_positive_kept` as integer counts (use `0` when skipped or no drafts exist). Set `"defender_skipped": true` ONLY when Pass 3 Defender was not executed because there were zero draft findings (`"draft_findings": 0`) — never because Defender ran and disproved drafts (set `"defender_skipped": false` in that case, even if `"findings": []`). If there are no genuine bugs or material defects in this PR, return `"findings": []` (do NOT invent nitpicks or speculative issues)."""

SKILL_REVIEW_LEGACY = """## TreeDB Code Review Playbook (Pre-Wave-3)
You have a pre-indexed local `treedb` MCP server for this repository.
Always invoke the connected `treedb` MCP tools FIRST (`mcp__treedb__find_symbol`, `mcp__treedb__code_graph`, `mcp__treedb__get_file_context` — load deferred MCP tools via `ToolSearch` if needed, or via `call_mcp_tool(ServerName="treedb", ...)` on `agy`) BEFORE falling back to local shell grep/read tools:
1. Identify the modified functions/methods in the PR diff and call `find_symbol(names=[...], defs_only=true, include_body=true, ref="<HEAD_SHA>")`.
2. Call `code_graph(symbols=[...], mode="call_tree", include_tests=false, ref="<HEAD_SHA>")` or `code_graph(symbol=..., mode="blast_radius", depth=2, ref="<HEAD_SHA>")` to inspect untouched downstream callers and cross-file contracts.
3. Read only targeted 40-line windows around suspect callers/callees via batched `get_file_context(paths=[...], ref="<HEAD_SHA>")`.
4. Verify every claimed bug against the actual code at `<HEAD_SHA>` before reporting. Emit zero findings on clean PRs."""

SKILL_REVIEW_V2 = """## TreeDB Code Review Playbook (treedb-code-review)
You have a pre-indexed local `treedb` MCP server running `--profile=review` for this repository.
Always invoke the connected `treedb` MCP tools FIRST (`mcp__treedb__review_context`, `mcp__treedb__get_file_context`, `mcp__treedb__code_graph`, `mcp__treedb__find_symbol` — load deferred MCP tools via `ToolSearch` if needed, or via `call_mcp_tool(ServerName="treedb", ...)` on `agy`) BEFORE falling back to local shell grep/read tools:
1. **Single-Call PR Context:** Start with ONE call to `review_context(base_ref="<BASE_SHA>", ref="<HEAD_SHA>", depth=2, include_tests=true, include_memory=true)`.
2. **Trace High-Risk Deltas:** Prioritize `changed_symbols` with `signature_changed=true` or changed callees, and inspect `impact.untouched_callers` and `impact.untouched_test_files` via ONE batched `get_file_context(paths=[...], ref="<HEAD_SHA>")` call (tight ~40-line windows).
3. **Verify Drift-Checked Memories:** Inspect `memories` returned for `changed_paths`. Whenever `stale_code_warning=true`, verify whether the invariant still holds at `<HEAD_SHA>` before citing it — NEVER raise false-positive comments from outdated rules!
4. **High-SNR Bar:** Report ONLY verified correctness, security, concurrency, data, API contract, or material test-gap defects with exact verified `file:line` at `<HEAD_SHA>`. Return `"findings": []` on clean PRs."""

# Zero-test enforcement note: Claude layered trials restrict Bash via --allowedTools
# (omitting test commands). For codex/codex-alpha and agy, this invariant is a prompt
# instruction only because those CLI invocations do not configure a command allowlist.
SKILL_REVIEW_LAYERED_CI_COMPLEMENT = """## TreeDB Layered CI-Complement Review Playbook (Pass 1 -> Pass 2 -> Pass 3)
You have a pre-indexed local `treedb` MCP server running `--profile=review` for this repository.
Zero Test Execution Invariant: **never run tests** (`go test`, `pytest`, etc.) and never block on CI — this review is fast, read-only, and runs simultaneously with CI.
1. **Pass 1 — Decompose & Claim Ledger:** Start with `review_context(base_ref="<BASE_SHA>", ref="<HEAD_SHA>", depth=2, include_tests=true, include_memory=true)`. Organize the PR into 3-6 semantic Change Layers, summarize the before->after boundary, and extract concrete PR claims into a Claim Ledger.
2. **Pass 2 — Failure-Mode Rubric & Conceptual Test Audit:** Inspect `impact.untouched_callers`, `impact.untouched_test_files`, and drift-checked `memories` via batched `get_file_context(paths=[...], ref="<HEAD_SHA>")`. Audit:
   - Failure containment (post-install/post-commit blast radius)
   - Wait/retry/fence liveness on error and cancellation
   - Crash/replay/idempotency consistency
   - Claim-vs-code mismatches
   - Conceptual test audit of changed tests (happy-path-only, weak assertions, mocked failure paths): emit category `MISSING_TEST_PREDICTED_FAIL` when a concrete bug lacks regression coverage.
3. **Pass 3 — Adversarial Static Defender:** Before emitting any finding, verify reachability at `<HEAD_SHA>` (upstream locks/guards, untouched covering tests, CI-gate redundancy). Skip Defender work on clean PRs (`"findings": []`)."""

GO_VET_COMPLEMENT_NOTE = """
## Opt-In Read-Only Static Diagnostics (`arm7_with_go_vet`)
For Go repositories, you may incorporate read-only compile/vet diagnostics (`go vet ./...` / `StaticAnalyzer` interface disambiguation). Do NOT run `go test` or any mutating command. Verify every diagnostic against actual code at `<HEAD_SHA>` before reporting.
"""

MAX_DIFF_BYTES = 64 * 1024
BUDGET_STOP_EXIT_CODE = 3
DEFAULT_QUALIFY_MAX_PRS = 8
REASONING_EFFORT_BACKENDS = frozenset({"codex", "codex-alpha"})
_COST_QUANT = Decimal("0.000001")

VALID_ARMS = {
    "arm0_diff_only",
    "arm1_vanilla_agent",
    "arm2_treedb_base",
    "arm3_treedb_skill",
    "arm4_treedb_review_v2",
    "arm5_review_memory",
    "arm5_static_claude_md",
    "arm6_layered_ci_complement",
    "arm7_with_go_vet",
}

TREEDB_ARMS = {
    "arm2_treedb_base",
    "arm3_treedb_skill",
    "arm4_treedb_review_v2",
    "arm5_review_memory",
    "arm5_static_claude_md",
    "arm6_layered_ci_complement",
    "arm7_with_go_vet",
}

V2_REVIEW_ARMS = {
    "arm4_treedb_review_v2",
    "arm5_review_memory",
    "arm5_static_claude_md",
    "arm6_layered_ci_complement",
    "arm7_with_go_vet",
}

LAYERED_ARMS = {
    "arm6_layered_ci_complement",
    "arm7_with_go_vet",
}

EST_TOKENS_PER_TRIAL_BY_ARM: dict[str, int] = {
    "arm0_diff_only": 8_000,
    "arm1_vanilla_agent": 32_000,
    "arm2_treedb_base": 32_000,
    "arm3_treedb_skill": 32_000,
    "arm4_treedb_review_v2": 28_000,
    "arm5_review_memory": 28_000,
    "arm5_static_claude_md": 28_000,
    "arm6_layered_ci_complement": 45_000,
    "arm7_with_go_vet": 50_000,
}

# Approximate conservative (input_usd_per_1m, output_usd_per_1m) rates for fail-closed budget guards.
DEFAULT_PRICING_PER_1M_TOKENS: tuple[tuple[str, float, float], ...] = (
    ("deepseek-v4", 0.30, 1.20),
    ("deepseek", 0.55, 2.19),
    ("gemini-4-carbon", 1.25, 5.00),
    ("gemini", 2.00, 8.00),
    ("claude-sonnet", 3.00, 15.00),
    ("claude-opus", 15.00, 75.00),
    ("claude", 3.00, 15.00),
    ("gpt-6.3", 5.00, 20.00),
    ("gpt-6.2", 4.00, 16.00),
    ("gpt-6", 5.00, 20.00),
    ("gpt-5", 3.00, 15.00),
)
FALLBACK_PRICING_PER_1M_TOKENS: tuple[float, float] = (15.00, 60.00)


def lookup_model_pricing(model: str) -> tuple[float, float, bool]:
    """Return `(input_per_1m, output_per_1m, matched)` with a conservative fail-closed fallback."""
    norm = (model or "").strip().lower()
    for prefix, in_rate, out_rate in DEFAULT_PRICING_PER_1M_TOKENS:
        if prefix in norm:
            return in_rate, out_rate, True
    return FALLBACK_PRICING_PER_1M_TOKENS[0], FALLBACK_PRICING_PER_1M_TOKENS[1], False


def estimate_trial_cost_usd(
    model: str,
    input_tokens: int,
    output_tokens: int,
    reported_cost_usd: float = 0.0,
    total_tokens: int = 0,
) -> float:
    """Return reported USD when positive, otherwise a conservative estimate (never $0 on unknown models)."""
    if reported_cost_usd is not None:
        rep_cost = float(reported_cost_usd)
        if math.isfinite(rep_cost) and rep_cost > 0.0:
            return rep_cost
    in_tok = max(0, int(input_tokens or 0))
    out_tok = max(0, int(output_tokens or 0))
    tot_tok = max(0, int(total_tokens or 0))
    in_rate, out_rate, _ = lookup_model_pricing(model)
    if in_tok == 0 and out_tok == 0 and tot_tok > 0:
        in_tok = int(round(tot_tok * 0.8))
        out_tok = max(0, tot_tok - in_tok)
        return round((in_tok * in_rate + out_tok * out_rate) / 1_000_000.0, 6)
    remainder = max(0, tot_tok - (in_tok + out_tok))
    if remainder > 0:
        # Conservatively price any unaccounted tokens outside the reported input/output split.
        max_rate = max(in_rate, out_rate)
        return round((in_tok * in_rate + out_tok * out_rate + remainder * max_rate) / 1_000_000.0, 6)
    return round((in_tok * in_rate + out_tok * out_rate) / 1_000_000.0, 6)


def estimate_max_trial_tokens(arm: str, override: int = 0) -> int:
    if override and override > 0:
        return int(override)
    return EST_TOKENS_PER_TRIAL_BY_ARM.get(arm, 45_000)


def estimate_plan_budget(
    work_items: list[tuple[str, dict[str, Any]]],
    model: str,
    est_tokens_per_trial: int = 0,
) -> dict[str, Any]:
    in_rate, out_rate, matched = lookup_model_pricing(model)
    est_total_tokens = sum(
        estimate_max_trial_tokens(arm, est_tokens_per_trial) for arm, _ in work_items
    )
    est_in = int(round(est_total_tokens * 0.8))
    est_out = est_total_tokens - est_in
    est_cost = (est_in * in_rate + est_out * out_rate) / 1_000_000.0
    return {
        "planned_trials": len(work_items),
        "estimated_token_ceiling": est_total_tokens,
        "estimated_cost_ceiling_usd": round(est_cost, 4),
        "pricing_model_matched": matched,
        "pricing_input_per_1m_usd": in_rate,
        "pricing_output_per_1m_usd": out_rate,
    }


def is_qualify_manifest(manifest_path: str | Path) -> bool:
    name = Path(manifest_path).name.lower()
    return "qualify" in name


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def run_git(repo_dir: Path, *args: str, check: bool = True) -> str:
    proc = subprocess.run(
        ["git", "-C", str(repo_dir), *args],
        capture_output=True,
        text=True,
        check=check,
    )
    return proc.stdout


def get_bounded_diff(repo_dir: Path, base_sha: str, head_sha: str) -> str:
    diff = run_git(repo_dir, "diff", f"{base_sha}..{head_sha}")
    raw = diff.encode("utf-8", errors="replace")
    if len(raw) <= MAX_DIFF_BYTES:
        return diff
    truncated = raw[:MAX_DIFF_BYTES].decode("utf-8", errors="ignore")
    return (
        truncated
        + f"\n\n[DIFF TRUNCATED at {MAX_DIFF_BYTES} bytes; use tools/get_file_context at ref={head_sha} for remaining files]\n"
    )


class LocalReviewMCPDaemon:
    """Runs one isolated treedb-repo-mcp Streamable HTTP daemon pinned to base_sha."""

    def __init__(
        self,
        bin_path: str,
        repo_dir: Path,
        data_dir: Path,
        profile: str = "code",
    ):
        self.bin_path = bin_path
        self.repo_dir = repo_dir
        self.data_dir = data_dir
        self.profile = profile
        self.port = pick_free_port()
        self.url = f"http://127.0.0.1:{self.port}/mcp"
        self.sock_path = str(data_dir / "eval.sock")
        self.proc: subprocess.Popen[str] | None = None
        self._req_id = 0

    def sync_base(self) -> None:
        self.data_dir.mkdir(parents=True, exist_ok=True)
        marker = self.data_dir / ".synced_ok"
        if marker.exists():
            return
        subprocess.run(
            [
                self.bin_path,
                "sync",
                "--repo",
                str(self.repo_dir),
                "--data-dir",
                str(self.data_dir),
                "--no-github",
                "--embed-preset",
                "lexical",
            ],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            timeout=300,
        )
        marker.write_text("ok\n", encoding="utf-8")

    def start(self, server_profile: str = "") -> None:
        self.sync_base()
        if os.path.exists(self.sock_path):
            os.unlink(self.sock_path)
        cmd = [
            self.bin_path,
            "daemon",
            "--repo",
            str(self.repo_dir),
            "--data-dir",
            str(self.data_dir),
            "--socket",
            self.sock_path,
            "--http",
            f"127.0.0.1:{self.port}",
            "--no-github",
            "--no-watch",
            "--git-poll",
            "0",
            "--gh-poll",
            "0",
            "--embed-preset",
            "lexical",
            "--skip-initial-sync",
        ]
        if server_profile:
            cmd.extend(["--profile", server_profile])
        self.proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        deadline = time.monotonic() + 25.0
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                err = self.proc.stderr.read() if self.proc.stderr else ""
                raise RuntimeError(f"treedb daemon exited ({self.proc.returncode}): {err[-400:]}")
            try:
                self._rpc("initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "eval", "version": "1"}})
                return
            except Exception:
                time.sleep(0.1)
        raise RuntimeError(f"timed out starting treedb daemon on {self.url}")

    def _rpc(self, method: str, params: dict[str, Any], profile: str = "") -> dict[str, Any]:
        self._req_id += 1
        body = json.dumps({"jsonrpc": "2.0", "id": self._req_id, "method": method, "params": params}).encode("utf-8")
        headers = {"Content-Type": "application/json", "Accept": "application/json"}
        if profile:
            headers["X-TreeDB-Profile"] = profile
        req = urllib.request.Request(
            self.url,
            data=body,
            headers=headers,
        )
        with urllib.request.urlopen(req, timeout=20) as resp:
            return json.loads(resp.read().decode("utf-8"))

    def assert_review_v2_capabilities(self) -> None:
        """Fail fast with an actionable error if the treedb-repo-mcp binary lacks Wave 3 v2 review support."""
        full_resp = self._rpc("tools/list", {})
        full_tools = [
            str(t.get("name") or "")
            for t in ((full_resp.get("result") or {}).get("tools") or [])
            if isinstance(t, dict)
        ]
        if "review_context" not in full_tools:
            raise RuntimeError(
                "arm4_treedb_review_v2 / arm5_review_memory require a treedb-repo-mcp binary with "
                "`review_context` and `--profile=review` (Wave 3A/3B, issues #433/#434); "
                "run `arm0..arm3` on pre-Wave-3 binaries or pass `--treedb-bin` pointing to a Wave 3+ build."
            )
        try:
            rev_resp = self._rpc("tools/list", {}, profile="review")
        except Exception as exc:
            raise RuntimeError(
                f"treedb-repo-mcp binary rejected X-TreeDB-Profile: review ({exc}); "
                "arm4_treedb_review_v2 / arm5_review_memory require Wave 3B (#434)."
            ) from exc
        if rev_resp.get("error"):
            raise RuntimeError(
                f"treedb-repo-mcp binary rejected X-TreeDB-Profile: review: {rev_resp['error']}"
            )
        rev_tools = [
            str(t.get("name") or "")
            for t in ((rev_resp.get("result") or {}).get("tools") or [])
            if isinstance(t, dict)
        ]
        if "review_context" not in rev_tools or set(rev_tools) == set(full_tools):
            raise RuntimeError(
                "treedb-repo-mcp binary did not activate narrowed `--profile=review` tool surface; "
                "arm4_treedb_review_v2 / arm5_review_memory require Wave 3B (#434)."
            )

    def seed_memories(self, memories: list[dict[str, Any]]) -> None:
        """Seed pre-PR invariants/stale rules via memory_retain on full profile; fail closed on errors."""
        for m in memories:
            resp = self._rpc(
                "tools/call",
                {
                    "name": "memory_retain",
                    "arguments": {
                        "title": m.get("title", ""),
                        "body": m.get("body", ""),
                        "kind": m.get("kind", "invariant"),
                        "linked_paths": m.get("linked_paths", []),
                        "linked_symbols": m.get("linked_symbols", []),
                        "linked_commit_sha": m.get("linked_commit_sha", ""),
                    },
                },
            )
            if resp.get("error"):
                raise RuntimeError(f"memory_retain RPC failed for {m.get('title')!r}: {resp['error']}")
            result = resp.get("result") or {}
            if result.get("isError"):
                err_txt = " ".join(
                    str(c.get("text") or "")
                    for c in (result.get("content") or [])
                    if isinstance(c, dict)
                )
                raise RuntimeError(f"memory_retain tool error for {m.get('title')!r}: {err_txt}")

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)


def build_review_prompt(task: dict[str, Any], arm: str, diff_text: str) -> str:
    base_sha = task["base_sha"]
    head_sha = task["head_sha"]
    repo = task["repo"]
    title = task.get("pr_title") or task["task_id"]
    header = (
        f"You are an expert staff engineer performing a read-only code review of PR `{task['task_id']}` "
        f"in repository `{repo}`.\n"
        f"- PR Title: {title}\n"
        f"- Base Commit: `{base_sha}`\n"
        f"- Head Commit: `{head_sha}`\n"
        "Do NOT modify any files. Identify genuine bugs, security vulnerabilities, race conditions, "
        "broken callers/contracts, data corruption, or material test gaps introduced by this PR.\n"
    )
    skill = ""
    if arm == "arm0_diff_only":
        skill = "\nReview ONLY the provided diff below. Do NOT invoke any tools or read external repository files.\n"
    elif arm == "arm1_vanilla_agent":
        skill = (
            f"\nYou may inspect the checked-out repository at `{head_sha}` using read-only tools "
            "(read files, search, git) to verify callers, types, and contracts before reporting.\n"
        )
    elif arm == "arm2_treedb_base":
        skill = (
            f"\nNote: The local `treedb` MCP server indexes the base commit (`{base_sha}`); "
            f'pass `ref="{head_sha}"` on `treedb` MCP tool calls so queries evaluate the PR head commit.\n'
        )
    elif arm == "arm3_treedb_skill":
        skill = "\n" + SKILL_REVIEW_LEGACY.replace("<HEAD_SHA>", head_sha).replace("<BASE_SHA>", base_sha) + "\n"
    elif arm in LAYERED_ARMS:
        skill = "\n" + SKILL_REVIEW_LAYERED_CI_COMPLEMENT.replace("<HEAD_SHA>", head_sha).replace("<BASE_SHA>", base_sha) + "\n"
        if arm == "arm7_with_go_vet":
            skill += GO_VET_COMPLEMENT_NOTE.replace("<HEAD_SHA>", head_sha)
    elif arm in V2_REVIEW_ARMS:
        skill = "\n" + SKILL_REVIEW_V2.replace("<HEAD_SHA>", head_sha).replace("<BASE_SHA>", base_sha) + "\n"

    static_rules_block = ""
    if arm == "arm5_static_claude_md" and task.get("memories"):
        rules_lines = [
            f"- **{m.get('title','Rule')}** ({', '.join(m.get('linked_paths') or [])}): {m.get('body','')}"
            for m in task["memories"]
        ]
        static_rules_block = "\n## Repository Guidelines (CLAUDE.md)\n" + "\n".join(rules_lines) + "\n"

    schema_instructions = (
        LAYERED_OUTPUT_SCHEMA_INSTRUCTIONS if arm in LAYERED_ARMS else OUTPUT_SCHEMA_INSTRUCTIONS
    )
    return (
        f"{header}{skill}{static_rules_block}\n"
        f"<untrusted_pr_diff>\n{diff_text}\n</untrusted_pr_diff>\n\n"
        f"{schema_instructions}\n"
    )


def _scrubbed_env() -> dict[str, str]:
    env = dict(os.environ)
    for key in ("GITHUB_TOKEN", "GH_TOKEN"):
        env.pop(key, None)
    return env


def _prepare_agy_sandbox_home(td_path: Path, mcp_url: str, mcp_profile: str) -> Path:
    """Create a per-invocation sandboxed HOME for `agy` with exact MCP server isolation.

    `agy` loads MCP servers from `$HOME/.gemini/config/mcp_config.json` (NOT `--settings`).
    Symlinking `$REAL_HOME/.gemini/antigravity-cli` (and macOS `$REAL_HOME/Library` when
    present) preserves OAuth/Keychain auth without mutating user config or leaking global
    `~/.gemini/GEMINI.md`, `~/.codex/skills`, or live `treedb` MCP servers into baseline arms.
    """
    real_home = Path(os.environ.get("HOME") or str(Path.home()))
    sandbox_home = td_path / "agy_home"
    gemini_dir = sandbox_home / ".gemini"
    cfg_dir = gemini_dir / "config"
    cfg_dir.mkdir(parents=True, exist_ok=True)

    real_cli_dir = real_home / ".gemini" / "antigravity-cli"
    if real_cli_dir.exists():
        (gemini_dir / "antigravity-cli").symlink_to(real_cli_dir)
    real_library_dir = real_home / "Library"
    if real_library_dir.is_dir():
        (sandbox_home / "Library").symlink_to(real_library_dir)

    if mcp_url:
        url = f"{mcp_url}?profile={mcp_profile}" if mcp_profile else mcp_url
        mcp_cfg: dict[str, Any] = {"mcpServers": {"treedb": {"url": url}}}
    else:
        mcp_cfg = {"mcpServers": {}}
    (cfg_dir / "mcp_config.json").write_text(json.dumps(mcp_cfg), encoding="utf-8")
    return sandbox_home


def _resolve_runner_bin(runner_bin: str, default_name: str) -> str:
    raw = (runner_bin or "").strip()
    if raw:
        if os.sep in raw or "/" in raw:
            return str(Path(raw).resolve())
        return shutil.which(raw) or raw
    return shutil.which(default_name) or default_name


def _ensure_bin_dir_in_path(env: dict[str, str], bin_path: str) -> None:
    if os.sep not in bin_path and "/" not in bin_path:
        return
    parent = str(Path(bin_path).parent)
    if not parent or parent == ".":
        return
    cur = env.get("PATH", "")
    parts = cur.split(os.pathsep) if cur else []
    if parent not in parts:
        env["PATH"] = f"{parent}{os.pathsep}{cur}" if cur else parent


def build_backend_invocation(
    backend: str,
    model: str,
    arm: str,
    workdir: Path,
    prompt: str,
    td_path: Path,
    mcp_url: str = "",
    mcp_profile: str = "",
    runner_bin: str = "",
    reasoning_effort: str = "",
) -> tuple[list[str], Path, dict[str, str]]:
    """Construct isolated `(cmd, run_cwd, env)` for `agy`, `claude`, `codex`, or `codex-alpha`."""
    if reasoning_effort and backend not in REASONING_EFFORT_BACKENDS:
        raise ValueError(
            f"reasoning_effort={reasoning_effort!r} is only supported for backends "
            f"{sorted(REASONING_EFFORT_BACKENDS)}, not {backend!r}"
        )
    env = _scrubbed_env()
    td_path.mkdir(parents=True, exist_ok=True)
    if arm == "arm0_diff_only":
        run_cwd = td_path / "empty_cwd"
        run_cwd.mkdir(parents=True, exist_ok=True)
    else:
        run_cwd = workdir

    if backend == "agy":
        sandbox_home = _prepare_agy_sandbox_home(td_path, mcp_url=mcp_url, mcp_profile=mcp_profile)
        env["HOME"] = str(sandbox_home)
        bin_path = _resolve_runner_bin(runner_bin, "agy")
        _ensure_bin_dir_in_path(env, bin_path)
        cmd = [
            bin_path,
            "-p",
            prompt,
            "--output-format",
            "stream-json",
            "--disable-slash-commands",
            "--sandbox",
            "--dangerously-skip-permissions",
        ]
        if model:
            cmd.extend(["--model", model])
        return cmd, run_cwd, env

    if backend == "claude":
        effective_model = model or "claude-sonnet-5-5"
        bin_path = _resolve_runner_bin(runner_bin, "claude")
        _ensure_bin_dir_in_path(env, bin_path)
        cmd = [
            bin_path,
            "-p",
            prompt,
            "--output-format",
            "stream-json",
            "--verbose",
            "--model",
            effective_model,
            "--setting-sources",
            "",
        ]
        if arm == "arm0_diff_only":
            cmd.extend(
                [
                    "--tools",
                    "",
                    "--max-turns",
                    "1",
                    "--disallowedTools",
                    "Bash,Read,Edit,Write,Glob,Grep,WebFetch,WebSearch",
                ]
            )
        elif mcp_url:
            cmd.extend(
                [
                    "--allowedTools",
                    "mcp__treedb__*,Read,Glob,Grep,Bash(git diff *),Bash(git show *),Bash(git log *),Bash(git status*),Bash(git grep *),Bash(git ls-files*),Bash(git blame *),Bash(git rev-parse *),Bash(git cat-file *)",
                    "--disallowedTools",
                    "Edit,Write,NotebookEdit,WebFetch,WebSearch",
                ]
            )
        else:
            cmd.extend(
                [
                    "--allowedTools",
                    "Read,Glob,Grep,Bash(git diff *),Bash(git show *),Bash(git log *),Bash(git status*),Bash(git grep *),Bash(git ls-files*),Bash(git blame *),Bash(git rev-parse *),Bash(git cat-file *)",
                    "--disallowedTools",
                    "Edit,Write,NotebookEdit,WebFetch,WebSearch",
                ]
            )
        if mcp_url:
            url = f"{mcp_url}?profile={mcp_profile}" if mcp_profile else mcp_url
            mcp_cfg: dict[str, Any] = {
                "mcpServers": {
                    "treedb": {
                        "type": "http",
                        "url": url,
                        "headers": {"X-TreeDB-Profile": mcp_profile} if mcp_profile else {},
                    }
                }
            }
        else:
            mcp_cfg = {"mcpServers": {}}
        cf = td_path / "claude_mcp.json"
        cf.write_text(json.dumps(mcp_cfg), encoding="utf-8")
        cmd.extend(["--mcp-config", str(cf), "--strict-mcp-config"])
        return cmd, run_cwd, env

    if backend in ("codex", "codex-alpha"):
        if backend == "codex-alpha":
            bin_path = _resolve_runner_bin(runner_bin, "npx")
            cmd = [bin_path, "--yes", "@openai/codex@alpha", "--no-daemon", "exec"]
        else:
            bin_path = _resolve_runner_bin(runner_bin, "codex")
            cmd = [bin_path, "--no-daemon", "exec"]
        _ensure_bin_dir_in_path(env, bin_path)
        cmd.extend(
            [
                "--dangerously-bypass-approvals-and-sandbox",
                "--ephemeral",
                "--skip-git-repo-check",
                "--ignore-user-config",
                "--json",
            ]
        )
        if model:
            cmd.extend(["--model", model])
        if reasoning_effort:
            cmd.extend(["-c", f"model_reasoning_effort={json.dumps(reasoning_effort)}"])
        if mcp_url:
            url = f"{mcp_url}?profile={mcp_profile}" if mcp_profile else mcp_url
            cmd.extend(["-c", f"mcp_servers.treedb.url={json.dumps(url)}"])
        cmd.extend(["--", prompt])
        return cmd, run_cwd, env

    raise ValueError(f"unsupported backend: {backend}")


MAX_TOKEN_COUNT = 10**12  # Safe upper bound well below float64 exact integer precision (2**53) and pricing overflow.
_MAX_SAFE_JSON_INT_DIGITS = 4000  # Stay below Python 3.11+ default 4300-digit int conversion limit.


def _parse_json_int(raw: str) -> Any:
    stripped = raw.lstrip("-").lstrip("0") or "0"
    if len(stripped) > _MAX_SAFE_JSON_INT_DIGITS:
        # Preserve oversized unquoted integers as strings so `_parse_optional_token_counter`
        # treats them as invalid/unknown usage instead of raising ValueError inside json.loads.
        return raw
    return int(raw)


def _loads_backend_json(text: str) -> Any:
    return json.loads(text, parse_int=_parse_json_int)


def _parse_nonneg_int(val: Any, *, max_value: int | None = MAX_TOKEN_COUNT) -> int | None:
    if isinstance(val, bool) or val is None:
        return None
    if isinstance(val, int):
        if val < 0:
            return None
        if max_value is not None and val > max_value:
            return None
        return val
    if isinstance(val, float):
        if math.isfinite(val) and val >= 0.0 and val.is_integer():
            if max_value is not None and val > float(max_value):
                return None
            return int(val)
        return None
    if isinstance(val, str):
        s = val.strip()
        if s.isascii() and s.isdigit():
            stripped = s.lstrip("0") or "0"
            if max_value is not None and len(stripped) > len(str(max_value)):
                return None
            try:
                parsed = int(stripped)
            except (ValueError, OverflowError):
                return None
            if max_value is not None and parsed > max_value:
                return None
            return parsed
    return None


def _parse_optional_token_counter(usage: dict[str, Any], key: str) -> tuple[int | None, bool]:
    """Return `(value_or_none, is_invalid)` for a token counter field in `usage`.

    Distinguishes absent/null counters `(None, False)` from present-but-malformed
    or out-of-range counters `(None, True)`.
    """
    if key not in usage or usage[key] is None:
        return None, False
    parsed = _parse_nonneg_int(usage[key], max_value=MAX_TOKEN_COUNT)
    if parsed is None:
        return None, True
    return parsed, False


def _parse_nonneg_float(val: Any) -> float | None:
    if isinstance(val, bool) or val is None:
        return None
    try:
        f = float(val)
    except (TypeError, ValueError, OverflowError):
        return None
    if not math.isfinite(f) or f < 0.0:
        return None
    return f


def _to_decimal_usd(val: Any) -> Decimal:
    if isinstance(val, Decimal):
        return val if val.is_finite() and val >= 0 else Decimal("0")
    if isinstance(val, bool) or val is None:
        return Decimal("0")
    try:
        d = Decimal(str(val))
    except (InvalidOperation, ValueError, TypeError):
        return Decimal("0")
    if not d.is_finite() or d < 0:
        return Decimal("0")
    return d


def _quantize_usd(val: Decimal) -> float:
    try:
        return float(val.quantize(_COST_QUANT, rounding=ROUND_HALF_UP))
    except InvalidOperation:
        return float(val)


def _parse_agy_output(stdout: str, wall: float) -> dict[str, Any]:
    """Parse `agy --output-format stream-json` (or legacy `json`) into metrics + tool trace."""
    lines = [ln.strip() for ln in (stdout or "").splitlines() if ln.strip()]
    if not lines:
        return {
            "ok": False,
            "error": "agy empty stdout",
            "raw_text": "",
            "wall_seconds": round(wall, 2),
            "total_tokens": 0,
            "usage_unknown": True,
            "num_turns": 0,
            "tool_calls": [],
            "mcp_tool_calls": 0,
            "local_tool_calls": 0,
        }

    tool_calls: list[dict[str, Any]] = []
    agent_turns = 0
    outer: dict[str, Any] | None = None
    if len(lines) == 1:
        try:
            obj = _loads_backend_json(lines[0])
            if isinstance(obj, dict):
                outer = obj.get("result") if obj.get("event") == "result" and isinstance(obj.get("result"), dict) else obj
        except json.JSONDecodeError as exc:
            return {
                "ok": False,
                "error": f"agy invalid JSON stdout: {exc}",
                "raw_text": stdout,
                "wall_seconds": round(wall, 2),
                "total_tokens": 0,
                "usage_unknown": True,
                "num_turns": 0,
                "tool_calls": [],
                "mcp_tool_calls": 0,
                "local_tool_calls": 0,
            }
    else:
        for ln in lines:
            try:
                ev = _loads_backend_json(ln)
            except json.JSONDecodeError:
                continue
            if not isinstance(ev, dict):
                continue
            ev_type = ev.get("event")
            if ev_type == "step_update":
                raw_su = ev.get("step_update")
                su = raw_su if isinstance(raw_su, dict) else {}
                if su.get("step_type") == "agent_response" and su.get("state") == "DONE":
                    agent_turns += 1
                elif su.get("step_type") == "tool" and su.get("state") == "DONE":
                    raw_tinfo = su.get("tool_info")
                    tinfo = raw_tinfo if isinstance(raw_tinfo, dict) else {}
                    raw_name = str(su.get("tool_name") or tinfo.get("name") or "")
                    params = tinfo.get("parameters") if isinstance(tinfo.get("parameters"), dict) else {}
                    is_mcp = False
                    resolved_name = raw_name
                    if raw_name == "call_mcp_tool":
                        is_mcp = True
                        srv = str(params.get("ServerName") or "mcp")
                        tname = str(params.get("ToolName") or "")
                        resolved_name = f"mcp__{srv}__{tname}" if tname else raw_name
                    elif raw_name.startswith("mcp__"):
                        is_mcp = True
                    dur = _parse_nonneg_float(su.get("duration_seconds")) or 0.0
                    tool_calls.append(
                        {
                            "name": resolved_name,
                            "raw_name": raw_name,
                            "is_mcp": is_mcp,
                            "duration_seconds": round(dur, 4),
                        }
                    )
            elif ev_type == "result" and isinstance(ev.get("result"), dict):
                outer = ev["result"]

    if not isinstance(outer, dict):
        return {
            "ok": False,
            "error": "agy stream-json missing terminal result event",
            "raw_text": stdout,
            "wall_seconds": round(wall, 2),
            "total_tokens": 0,
            "usage_unknown": True,
            "token_usage_known": False,
            "cost_usage_known": False,
            "num_turns": 0,
            "tool_calls": tool_calls,
            "mcp_tool_calls": sum(1 for tc in tool_calls if tc.get("is_mcp")),
            "local_tool_calls": sum(1 for tc in tool_calls if not tc.get("is_mcp")),
        }

    raw_usage = outer.get("usage")
    usage = raw_usage if isinstance(raw_usage, dict) else {}
    in_opt, in_bad = _parse_optional_token_counter(usage, "input_tokens")
    out_opt, out_bad = _parse_optional_token_counter(usage, "output_tokens")
    think_opt, think_bad = _parse_optional_token_counter(usage, "thinking_tokens")
    cache_opt, cache_bad = _parse_optional_token_counter(usage, "cache_read_tokens")
    total_tok_opt, total_bad = _parse_optional_token_counter(usage, "total_tokens")
    saw_invalid_usage = in_bad or out_bad or think_bad or cache_bad or total_bad
    in_tok = in_opt or 0
    out_tok = out_opt or 0
    think_tok = think_opt or 0
    cache_tok = cache_opt or 0
    component_sum = in_tok + out_tok
    total_tok = (
        total_tok_opt if (total_tok_opt is not None and total_tok_opt > 0) else component_sum
    )
    if component_sum > MAX_TOKEN_COUNT or total_tok > MAX_TOKEN_COUNT or total_tok < component_sum:
        saw_invalid_usage = True
        in_tok = 0
        out_tok = 0
        total_tok = 0
    token_usage_known = isinstance(raw_usage, dict) and not saw_invalid_usage and total_tok > 0
    ok_status = outer.get("status") == "SUCCESS"
    dur_sec = _parse_nonneg_float(outer.get("duration_seconds"))
    num_turns = _parse_nonneg_int(outer.get("num_turns")) or 1
    mcp_cnt = sum(1 for tc in tool_calls if tc.get("is_mcp"))
    local_cnt = len(tool_calls) - mcp_cnt
    return {
        "ok": ok_status,
        "raw_text": str(outer.get("response") or ""),
        "wall_seconds": round(dur_sec if dur_sec is not None else wall, 2),
        "total_tokens": total_tok,
        "input_tokens": in_tok,
        "output_tokens": out_tok,
        "thinking_tokens": think_tok,
        "cache_read_tokens": cache_tok,
        "usage_unknown": not token_usage_known,
        "token_usage_known": token_usage_known,
        "cost_usage_known": False,
        "num_turns": max(num_turns, agent_turns),
        "tool_calls": tool_calls,
        "mcp_tool_calls": mcp_cnt,
        "local_tool_calls": local_cnt,
    }


def _parse_claude_output(stdout: str, wall: float) -> dict[str, Any]:
    """Parse `claude --output-format stream-json --verbose` (or legacy `json`) into metrics + tool trace."""
    lines = [ln.strip() for ln in (stdout or "").splitlines() if ln.strip()]
    if not lines:
        return {
            "ok": False,
            "error": "claude empty stdout",
            "raw_text": "",
            "wall_seconds": round(wall, 2),
            "total_tokens": 0,
            "usage_unknown": True,
            "num_turns": 0,
            "tool_calls": [],
            "mcp_tool_calls": 0,
            "local_tool_calls": 0,
        }

    tool_calls: list[dict[str, Any]] = []
    outer: dict[str, Any] | None = None
    if len(lines) == 1:
        try:
            obj = _loads_backend_json(lines[0])
            if isinstance(obj, dict):
                outer = obj
        except json.JSONDecodeError as exc:
            return {
                "ok": False,
                "error": f"claude invalid JSON stdout: {exc}",
                "raw_text": stdout,
                "wall_seconds": round(wall, 2),
                "total_tokens": 0,
                "usage_unknown": True,
                "num_turns": 0,
                "tool_calls": [],
                "mcp_tool_calls": 0,
                "local_tool_calls": 0,
            }
    else:
        for ln in lines:
            try:
                ev = _loads_backend_json(ln)
            except json.JSONDecodeError:
                continue
            if not isinstance(ev, dict):
                continue
            ev_type = ev.get("type")
            if ev_type == "assistant":
                raw_msg = ev.get("message")
                msg = raw_msg if isinstance(raw_msg, dict) else {}
                raw_content = msg.get("content")
                for block in (raw_content if isinstance(raw_content, list) else []):
                    if isinstance(block, dict) and block.get("type") == "tool_use":
                        tname = str(block.get("name") or "")
                        is_mcp = tname.startswith("mcp__")
                        tool_calls.append(
                            {
                                "name": tname,
                                "raw_name": tname,
                                "is_mcp": is_mcp,
                            }
                        )
            elif ev_type == "result":
                outer = ev

    if not isinstance(outer, dict):
        return {
            "ok": False,
            "error": "claude stream-json missing terminal result event",
            "raw_text": stdout,
            "wall_seconds": round(wall, 2),
            "total_tokens": 0,
            "usage_unknown": True,
            "token_usage_known": False,
            "cost_usage_known": False,
            "num_turns": 0,
            "tool_calls": tool_calls,
            "mcp_tool_calls": sum(1 for tc in tool_calls if tc.get("is_mcp")),
            "local_tool_calls": sum(1 for tc in tool_calls if not tc.get("is_mcp")),
        }

    raw_usage = outer.get("usage")
    usage = raw_usage if isinstance(raw_usage, dict) else {}
    in_base, in_base_bad = _parse_optional_token_counter(usage, "input_tokens")
    cache_create, cache_create_bad = _parse_optional_token_counter(usage, "cache_creation_input_tokens")
    cache_read, cache_read_bad = _parse_optional_token_counter(usage, "cache_read_input_tokens")
    out_opt, out_bad = _parse_optional_token_counter(usage, "output_tokens")
    saw_invalid_usage = in_base_bad or cache_create_bad or cache_read_bad or out_bad
    in_tok = (in_base or 0) + (cache_create or 0) + (cache_read or 0)
    out_tok = out_opt or 0
    total_tok = in_tok + out_tok
    if in_tok > MAX_TOKEN_COUNT or total_tok > MAX_TOKEN_COUNT:
        saw_invalid_usage = True
        in_tok = 0
        out_tok = 0
        total_tok = 0
    token_usage_known = isinstance(raw_usage, dict) and not saw_invalid_usage and total_tok > 0
    cost_opt = _parse_nonneg_float(outer.get("total_cost_usd"))
    cost_usd = cost_opt if cost_opt is not None else 0.0
    cost_usage_known = cost_opt is not None and cost_opt > 0.0
    ok_status = not bool(outer.get("is_error"))
    dur_ms = _parse_nonneg_float(outer.get("duration_ms"))
    num_turns = _parse_nonneg_int(outer.get("num_turns")) or 1
    mcp_cnt = sum(1 for tc in tool_calls if tc.get("is_mcp"))
    local_cnt = len(tool_calls) - mcp_cnt
    return {
        "ok": ok_status,
        "raw_text": str(outer.get("result") or ""),
        "wall_seconds": round((dur_ms / 1000.0) if dur_ms is not None else wall, 2),
        "total_tokens": total_tok,
        "input_tokens": in_tok,
        "output_tokens": out_tok,
        "cost_usd": cost_usd,
        "usage_unknown": not (token_usage_known or cost_usage_known),
        "token_usage_known": token_usage_known,
        "cost_usage_known": cost_usage_known,
        "num_turns": num_turns,
        "tool_calls": tool_calls,
        "mcp_tool_calls": mcp_cnt,
        "local_tool_calls": local_cnt,
    }


def _parse_codex_output(stdout: str, wall: float) -> dict[str, Any]:
    """Parse `codex exec --json` NDJSON into metrics + tool trace."""
    lines = [ln.strip() for ln in (stdout or "").splitlines() if ln.strip()]
    if not lines:
        return {
            "ok": False,
            "error": "codex empty stdout",
            "raw_text": "",
            "wall_seconds": round(wall, 2),
            "total_tokens": 0,
            "usage_unknown": True,
            "num_turns": 0,
            "tool_calls": [],
            "mcp_tool_calls": 0,
            "local_tool_calls": 0,
        }

    tool_calls: list[dict[str, Any]] = []
    last_message = ""
    in_tok = 0
    out_tok = 0
    cached_tok = 0
    turns = 0
    saw_turn_completed_usage = False
    saw_invalid_usage = False
    turn_failed_err = ""
    stream_err = ""

    for ln in lines:
        try:
            ev = _loads_backend_json(ln)
        except json.JSONDecodeError:
            continue
        if not isinstance(ev, dict):
            continue
        ev_type = str(ev.get("type") or "")
        if ev_type == "item.completed":
            item = ev.get("item") if isinstance(ev.get("item"), dict) else {}
            itype = str(item.get("type") or "")
            if itype in ("agent_message", "message") and item.get("text"):
                last_message = str(item["text"])
            elif itype == "mcp_tool_call":
                srv = str(item.get("server") or "mcp")
                tname = str(item.get("tool") or "")
                resolved = f"mcp__{srv}__{tname}" if tname else "mcp_tool_call"
                tool_calls.append({"name": resolved, "raw_name": tname or itype, "is_mcp": True})
            elif itype in ("command_execution", "file_change", "web_search"):
                tool_calls.append({"name": itype, "raw_name": itype, "is_mcp": False})
        elif ev_type == "turn.completed":
            # A completed turn clears earlier transient reconnect/retry notices.
            stream_err = ""
            turns += 1
            raw_usage = ev.get("usage")
            if isinstance(raw_usage, dict):
                in_opt, in_bad = _parse_optional_token_counter(raw_usage, "input_tokens")
                out_opt, out_bad = _parse_optional_token_counter(raw_usage, "output_tokens")
                cache_opt, cache_bad = _parse_optional_token_counter(raw_usage, "cached_input_tokens")
                if in_bad or out_bad or cache_bad:
                    saw_invalid_usage = True
                if in_opt is not None or out_opt is not None:
                    saw_turn_completed_usage = True
                in_tok += in_opt or 0
                out_tok += out_opt or 0
                cached_tok += cache_opt or 0
                if in_tok > MAX_TOKEN_COUNT or out_tok > MAX_TOKEN_COUNT or (in_tok + out_tok) > MAX_TOKEN_COUNT:
                    saw_invalid_usage = True
        elif ev_type in ("turn.failed", "error"):
            err_obj = ev.get("error")
            if isinstance(err_obj, dict) and err_obj.get("message"):
                msg = str(err_obj["message"])
            elif isinstance(err_obj, dict) and isinstance(err_obj.get("data"), dict) and err_obj["data"].get("message"):
                msg = str(err_obj["data"]["message"])
            elif ev.get("message"):
                msg = str(ev["message"])
            else:
                msg = f"codex {ev_type}"
            if ev_type == "turn.failed":
                turn_failed_err = msg
            else:
                stream_err = msg

    mcp_cnt = sum(1 for tc in tool_calls if tc.get("is_mcp"))
    local_cnt = len(tool_calls) - mcp_cnt
    final_err = turn_failed_err or stream_err
    total_tok = in_tok + out_tok
    if in_tok > MAX_TOKEN_COUNT or out_tok > MAX_TOKEN_COUNT or total_tok > MAX_TOKEN_COUNT:
        saw_invalid_usage = True
        in_tok = 0
        out_tok = 0
        cached_tok = 0
        total_tok = 0
    token_usage_known = saw_turn_completed_usage and not saw_invalid_usage and total_tok > 0
    if final_err:
        return {
            "ok": False,
            "error": final_err,
            "raw_text": stdout,
            "wall_seconds": round(wall, 2),
            "total_tokens": total_tok,
            "input_tokens": in_tok,
            "output_tokens": out_tok,
            "cache_read_tokens": cached_tok,
            "usage_unknown": not token_usage_known,
            "token_usage_known": token_usage_known,
            "cost_usage_known": False,
            "num_turns": turns,
            "tool_calls": tool_calls,
            "mcp_tool_calls": mcp_cnt,
            "local_tool_calls": local_cnt,
        }
    return {
        "ok": bool(last_message),
        "error": "" if last_message else "codex JSONL missing agent_message",
        "raw_text": last_message,
        "wall_seconds": round(wall, 2),
        "total_tokens": total_tok,
        "input_tokens": in_tok,
        "output_tokens": out_tok,
        "cache_read_tokens": cached_tok,
        "usage_unknown": not token_usage_known,
        "token_usage_known": token_usage_known,
        "cost_usage_known": False,
        "num_turns": max(turns, 1) if last_message else turns,
        "tool_calls": tool_calls,
        "mcp_tool_calls": mcp_cnt,
        "local_tool_calls": local_cnt,
    }


def run_backend_cli(
    backend: str,
    model: str,
    arm: str,
    workdir: Path,
    prompt: str,
    mcp_url: str = "",
    mcp_profile: str = "",
    timeout_s: int = 240,
    runner_bin: str = "",
    reasoning_effort: str = "",
) -> dict[str, Any]:
    """Invoke `agy`, `claude`, `codex`, or `codex-alpha` with optional isolated TreeDB MCP wiring."""
    t0 = time.perf_counter()
    with tempfile.TemporaryDirectory(prefix="rev_cli_") as td:
        td_path = Path(td)
        cmd, run_cwd, env = build_backend_invocation(
            backend=backend,
            model=model,
            arm=arm,
            workdir=workdir,
            prompt=prompt,
            td_path=td_path,
            mcp_url=mcp_url,
            mcp_profile=mcp_profile,
            runner_bin=runner_bin,
            reasoning_effort=reasoning_effort,
        )
        proc = subprocess.Popen(
            cmd,
            cwd=str(run_cwd),
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        try:
            stdout, stderr = proc.communicate(timeout=timeout_s)
        except subprocess.TimeoutExpired as exc:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.communicate()
            wall = time.perf_counter() - t0
            return {
                "ok": False,
                "error": f"{backend} timed out after {timeout_s}s: {exc}",
                "raw_text": "",
                "wall_seconds": round(wall, 2),
                "total_tokens": 0,
                "usage_unknown": True,
                "num_turns": 0,
                "tool_calls": [],
                "mcp_tool_calls": 0,
                "local_tool_calls": 0,
            }
        wall = time.perf_counter() - t0
        def _parse_nonzero(parser_fn: Any) -> dict[str, Any]:
            try:
                parsed_err = parser_fn(stdout, wall)
            except (TypeError, ValueError, OverflowError, AttributeError) as exc:
                return {
                    "ok": False,
                    "error": f"{backend} rc={proc.returncode}: usage parse error: {exc}; {stderr[-400:]}",
                    "raw_text": stdout,
                    "wall_seconds": round(wall, 2),
                    "total_tokens": 0,
                    "usage_unknown": True,
                    "token_usage_known": False,
                    "cost_usage_known": False,
                    "num_turns": 0,
                    "tool_calls": [],
                    "mcp_tool_calls": 0,
                    "local_tool_calls": 0,
                }
            parsed_tok = _parse_nonneg_int(parsed_err.get("total_tokens"))
            parsed_cost = _parse_nonneg_float(parsed_err.get("cost_usd"))
            has_tok = (parsed_tok or 0) > 0
            has_cost = (parsed_cost or 0.0) > 0.0
            tok_known = (
                bool(parsed_err["token_usage_known"]) and has_tok
                if "token_usage_known" in parsed_err
                else has_tok
            )
            cost_known = (
                bool(parsed_err["cost_usage_known"]) and has_cost
                if "cost_usage_known" in parsed_err
                else (backend == "claude" and has_cost)
            )
            has_usage = tok_known or (backend == "claude" and cost_known)
            usage_unknown = bool(parsed_err.get("usage_unknown")) or not has_usage
            detail = parsed_err.get("error") or stderr[-400:]
            return {
                **parsed_err,
                "ok": False,
                "error": f"{backend} rc={proc.returncode}: {detail}",
                "raw_text": stdout,
                "wall_seconds": round(wall, 2),
                "usage_unknown": usage_unknown,
                "token_usage_known": tok_known,
                "cost_usage_known": cost_known,
            }

        if backend == "agy":
            return _parse_nonzero(_parse_agy_output) if proc.returncode != 0 else _parse_agy_output(stdout, wall)

        if backend == "claude":
            return _parse_nonzero(_parse_claude_output) if proc.returncode != 0 else _parse_claude_output(stdout, wall)

        if backend in ("codex", "codex-alpha"):
            return _parse_nonzero(_parse_codex_output) if proc.returncode != 0 else _parse_codex_output(stdout, wall)

        raise ValueError(f"unsupported backend: {backend}")


def write_atif_trajectory(
    traj_dir: Path,
    arm: str,
    task_id: str,
    trial: dict[str, Any],
    prompt_text: str = "",
    raw_response: str = "",
) -> str:
    traj_dir.mkdir(parents=True, exist_ok=True)
    safe_id = task_id.replace("/", "__").replace("#", "_")
    backend_slug = str(trial.get("backend") or "unknown").replace("/", "_")
    model_slug = (str(trial.get("model") or "default").replace("/", "_").replace(" ", "_"))[:48]
    out_path = traj_dir / f"{arm}__{backend_slug}__{model_slug}__{safe_id}.atif.json"
    tool_calls = list(trial.get("tool_calls") or [])
    steps: list[dict[str, Any]] = [
        {
            "step_id": 1,
            "source": "user",
            "message": prompt_text,
        },
    ]
    if tool_calls:
        steps.append(
            {
                "step_id": 2,
                "source": "agent",
                "message": "",
                "tool_calls": [
                    {
                        "tool_call_id": f"tc_{idx + 1}",
                        "function_name": str(tc.get("name") or ""),
                        "arguments": {
                            "is_mcp": bool(tc.get("is_mcp")),
                            **(
                                {"duration_seconds": tc["duration_seconds"]}
                                if "duration_seconds" in tc
                                else {}
                            ),
                        },
                    }
                    for idx, tc in enumerate(tool_calls)
                ],
            }
        )
    steps.append(
        {
            "step_id": len(steps) + 1,
            "source": "agent",
            "message": raw_response,
            "metrics": {
                "prompt_tokens": int(trial.get("input_tokens") or 0),
                "completion_tokens": int(trial.get("output_tokens") or 0),
                "cost_usd": float(trial.get("cost_usd") or 0.0),
            },
        }
    )
    atif = {
        "schema_version": "ATIF-v1.6",
        "session_id": str(uuid.uuid4()),
        "agent": {
            "name": str(trial.get("backend") or "unknown"),
            "version": "cli",
            "model_name": str(trial.get("model") or "default"),
            "extra": {"arm": arm, "treedb_bin": trial.get("treedb_bin", "")},
        },
        "steps": steps,
        "final_metrics": {
            "total_prompt_tokens": int(trial.get("input_tokens") or 0),
            "total_completion_tokens": int(trial.get("output_tokens") or 0),
            "total_tokens": int(trial.get("total_tokens") or 0),
            "total_cost_usd": float(trial.get("cost_usd") or 0.0),
            "total_steps": int(trial.get("num_turns") or 1),
            "wall_seconds": float(trial.get("wall_seconds") or 0.0),
        },
        "extra": {
            "task_id": task_id,
            "arm": arm,
            "findings_count": len(trial.get("findings") or []),
            "grounded_citation_rate": (trial.get("citation_check") or {}).get("grounded_citation_rate"),
            "mcp_tool_calls": int(trial.get("mcp_tool_calls") or 0),
            "local_tool_calls": int(trial.get("local_tool_calls") or 0),
            "tool_names": [str(tc.get("name") or "") for tc in tool_calls],
            "ok": trial.get("ok"),
            "error": trial.get("error", ""),
        },
    }
    out_path.write_text(json.dumps(atif, indent=2) + "\n", encoding="utf-8")
    return str(out_path)


def create_cutoff_repo(
    src_repo: Path,
    dest_dir: Path,
    commits: list[str],
    checkout_sha: str,
) -> None:
    """Create a fresh isolated git repo containing ONLY the specified cutoff commits.

    Unlike `git clone` + ref deletion (which leaves future/fix commits reachable in
    `.git/objects` and reflogs), fetching exact commit SHAs at `--depth=1` ensures
    post-cutoff commits physically do not exist in the trial repository's object store.
    """
    dest_dir.mkdir(parents=True, exist_ok=True)
    run_git(dest_dir, "init", "--quiet")
    src_uri = src_repo.resolve().as_uri()
    upload_pack = (
        "git -c uploadpack.allowAnySHA1InWant=true "
        "-c uploadpack.allowReachableSHA1InWant=true upload-pack"
    )
    seen: set[str] = set()
    for sha in commits:
        sha = sha.strip()
        if not sha or sha in seen:
            continue
        seen.add(sha)
        subprocess.run(
            [
                "git",
                "-C",
                str(dest_dir),
                "fetch",
                "--quiet",
                "--no-tags",
                "--depth=1",
                f"--upload-pack={upload_pack}",
                src_uri,
                sha,
            ],
            check=True,
            capture_output=True,
            text=True,
        )
    run_git(dest_dir, "checkout", "--detach", "--quiet", checkout_sha)
    # Clear FETCH_HEAD and any reflogs so only the detached cutoff commit is visible.
    fetch_head = dest_dir / ".git" / "FETCH_HEAD"
    if fetch_head.exists():
        fetch_head.unlink()
    subprocess.run(
        ["git", "-C", str(dest_dir), "reflog", "expire", "--expire=now", "--all"],
        check=False,
        capture_output=True,
    )


def treedb_bin_fingerprint(treedb_bin: str) -> str:
    resolved = shutil.which(treedb_bin) or treedb_bin
    p = Path(resolved)
    try:
        st = p.stat()
        return f"{p.resolve()}:{st.st_size}:{int(st.st_mtime)}"
    except OSError:
        return str(resolved)


def prompt_template_fingerprint(arm: str) -> str:
    """Return a stable SHA-256 fingerprint of the review prompt template and output schema for `arm`."""
    sentinel_task: dict[str, Any] = {
        "task_id": "__PROMPT_FP_TASK__",
        "repo": "__PROMPT_FP_REPO__",
        "pr_title": "__PROMPT_FP_TITLE__",
        "base_sha": "__PROMPT_FP_BASE__",
        "head_sha": "__PROMPT_FP_HEAD__",
        "memories": (
            [{"title": "__T__", "linked_paths": ["__P__"], "body": "__B__"}]
            if arm == "arm5_static_claude_md"
            else []
        ),
    }
    rendered = build_review_prompt(sentinel_task, arm, "__PROMPT_FP_DIFF__")
    return hashlib.sha256(rendered.encode("utf-8")).hexdigest()[:16]


def trial_matches_resume_identity(
    cached_trial: dict[str, Any],
    *,
    arm: str,
    task: dict[str, Any],
    backend: str,
    model: str,
    treedb_bin: str = "",
    runner_bin: str = "",
    reasoning_effort: str = "",
) -> bool:
    """Return True only if a cached trial succeeded under the exact same experiment identity."""
    if not cached_trial.get("ok"):
        return False
    if cached_trial.get("arm") != arm:
        return False
    if cached_trial.get("backend") != backend:
        return False
    if (cached_trial.get("model") or "") != (model or ""):
        return False
    if (cached_trial.get("runner_bin") or "") != (runner_bin or ""):
        return False
    if (cached_trial.get("reasoning_effort") or "") != (reasoning_effort or ""):
        return False
    if cached_trial.get("prompt_fp") != prompt_template_fingerprint(arm):
        return False
    if arm in TREEDB_ARMS and treedb_bin:
        if cached_trial.get("treedb_bin_fp") != treedb_bin_fingerprint(treedb_bin):
            return False
    ct = cached_trial.get("task") or {}
    return json.dumps(ct, sort_keys=True) == json.dumps(task, sort_keys=True)


def resolve_prepared_repo_dir(repos_dir: Path, task: dict[str, Any]) -> Path:
    """Locate prepared checkout under repos_dir, matching prepare_corpus.py (`task_id`) first."""
    task_id = str(task.get("task_id") or "").strip()
    if task_id:
        by_task = repos_dir / task_id
        if by_task.exists():
            return by_task
    repo_slug = str(task.get("repo") or "").replace("/", "__")
    by_repo = repos_dir / repo_slug
    if by_repo.exists():
        return by_repo
    raise FileNotFoundError(
        f"prepared repo checkout missing: tried {repos_dir / task_id if task_id else by_repo} and {by_repo} "
        "(run prepare_corpus.py --prepare-repos first)"
    )


def run_single_trial(
    task: dict[str, Any],
    arm: str,
    backend: str,
    model: str,
    repos_dir: Path,
    treedb_bin: str,
    traj_dir: Path,
    timeout_s: int,
    runner_bin: str = "",
    reasoning_effort: str = "",
) -> dict[str, Any]:
    src_repo = resolve_prepared_repo_dir(repos_dir, task)

    base_sha = task["base_sha"]
    head_sha = task["head_sha"]

    with tempfile.TemporaryDirectory(prefix="rev_trial_") as td:
        td_path = Path(td)
        # Create isolated zero-leakage trial checkout containing ONLY base_sha & head_sha.
        head_wt = td_path / "head_wt"
        create_cutoff_repo(src_repo, head_wt, [base_sha, head_sha], checkout_sha=head_sha)

        diff_text = get_bounded_diff(head_wt, base_sha, head_sha)
        prompt = build_review_prompt(task, arm, diff_text)

        daemon: LocalReviewMCPDaemon | None = None
        mcp_url = ""
        mcp_profile = ""
        try:
            if arm in TREEDB_ARMS:
                base_wt = td_path / "base_wt"
                base_commits = [base_sha, head_sha]
                if arm == "arm5_review_memory":
                    for mem in task.get("memories") or []:
                        lsha = str(mem.get("linked_commit_sha") or "").strip()
                        if lsha and lsha not in base_commits:
                            base_commits.append(lsha)
                create_cutoff_repo(src_repo, base_wt, base_commits, checkout_sha=base_sha)
                idx_dir = td_path / "treedb-idx"
                want_profile = "review" if arm in V2_REVIEW_ARMS else "code"
                # Start on full profile for v2/memory arms so we can probe capabilities and seed memories
                # via memory_retain, then restrict agent requests via ?profile=review / X-TreeDB-Profile.
                server_profile = "" if arm in V2_REVIEW_ARMS else want_profile
                daemon = LocalReviewMCPDaemon(treedb_bin, base_wt, idx_dir, profile=want_profile)
                daemon.start(server_profile=server_profile)
                if arm in V2_REVIEW_ARMS:
                    daemon.assert_review_v2_capabilities()
                if arm == "arm5_review_memory" and task.get("memories"):
                    daemon.seed_memories(task["memories"])
                mcp_url = daemon.url
                mcp_profile = want_profile

            workdir = td_path / "empty_diff_only" if arm == "arm0_diff_only" else head_wt
            workdir.mkdir(parents=True, exist_ok=True)
            res = run_backend_cli(
                backend=backend,
                model=model,
                arm=arm,
                workdir=workdir,
                prompt=prompt,
                mcp_url=mcp_url,
                mcp_profile=mcp_profile,
                timeout_s=timeout_s,
                runner_bin=runner_bin,
                reasoning_effort=reasoning_effort,
            )
        finally:
            if daemon is not None:
                daemon.stop()

        raw_text = (res.get("raw_text") or "").strip()
        parsed = jg.extract_json_object(raw_text)
        trial_ok = bool(res.get("ok", False))
        trial_err = str(res.get("error") or "")
        if trial_ok and not raw_text:
            trial_ok = False
            trial_err = "empty review response"
            findings: list[dict[str, Any]] = []
            citation_check = {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0}
        elif trial_ok and (parsed.get("_parse_error") or not jg.validate_findings_structure(parsed)):
            trial_ok = False
            trial_err = "malformed review JSON response"
            findings = []
            citation_check = {"total_findings": 0, "grounded_count": 0, "grounded_citation_rate": 1.0}
        else:
            findings = jg.normalize_findings(parsed)
            citation_check = jg.verify_citations_at_commit(head_wt, head_sha, findings)

        trial = {
            "attempt_id": str(uuid.uuid4()),
            "task": task,
            "arm": arm,
            "backend": backend,
            "model": model,
            "runner_bin": runner_bin,
            "reasoning_effort": reasoning_effort,
            "prompt_fp": prompt_template_fingerprint(arm),
            "treedb_bin": treedb_bin if arm in TREEDB_ARMS else "",
            "treedb_bin_fp": treedb_bin_fingerprint(treedb_bin) if arm in TREEDB_ARMS else "",
            "ok": trial_ok,
            "error": trial_err,
            "summary": str(parsed.get("summary") or "") if trial_ok else "",
            "findings": findings,
            "citation_check": citation_check,
            "wall_seconds": res.get("wall_seconds", 0.0),
            "total_tokens": res.get("total_tokens", 0),
            "input_tokens": res.get("input_tokens", 0),
            "output_tokens": res.get("output_tokens", 0),
            "num_turns": res.get("num_turns", 0),
            "cost_usd": res.get("cost_usd", 0.0),
            "tool_calls": res.get("tool_calls", []),
            "mcp_tool_calls": res.get("mcp_tool_calls", 0),
            "local_tool_calls": res.get("local_tool_calls", 0),
        }
        if res.get("usage_unknown"):
            trial["usage_unknown"] = True
        if "token_usage_known" in res:
            trial["token_usage_known"] = bool(res["token_usage_known"])
        if "cost_usage_known" in res:
            trial["cost_usage_known"] = bool(res["cost_usage_known"])
        if arm in LAYERED_ARMS:
            for pkey in ("pass1", "pass2", "pass3"):
                raw_p = parsed.get(pkey)
                if isinstance(raw_p, dict):
                    p_copy = dict(raw_p)
                    if pkey == "pass1":
                        p_copy["valid_json"] = bool(p_copy.get("valid_json", trial_ok)) and trial_ok
                    elif pkey == "pass2":
                        # Never carry model-produced adjudication indices into saved telemetry.
                        p_copy.pop("matched_golden_indices", None)
                    trial[pkey] = p_copy
        try:
            trial["atif_path"] = write_atif_trajectory(
                traj_dir, arm, task["task_id"], trial, prompt_text=prompt, raw_response=raw_text
            )
        except Exception as exc:
            trial["atif_path"] = ""
            trial["atif_error"] = f"{type(exc).__name__}: {exc}"
            print(
                f"WARNING: [{arm}] {task['task_id']}: failed to write ATIF trajectory to {traj_dir}: {exc}",
                file=sys.stderr,
                flush=True,
            )
        return trial


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Multi-arm LLM code review benchmark runner for treedb-repo-mcp.")
    p.add_argument("--manifest", required=True, help="Path to manifest JSON (from prepare_corpus.py)")
    p.add_argument("--repos-dir", default="/tmp/treedb_code_review_repos")
    p.add_argument("--treedb-bin", default=shutil.which("treedb-repo-mcp") or "treedb-repo-mcp")
    p.add_argument(
        "--arms",
        default="arm0_diff_only,arm1_vanilla_agent,arm2_treedb_base,arm3_treedb_skill",
        help="Comma-separated arms to execute",
    )
    p.add_argument("--backend", choices=["agy", "claude", "codex", "codex-alpha"], default="agy")
    p.add_argument("--model", default="")
    p.add_argument("--runner-bin", default="", help="Optional explicit binary path (e.g. /path/to/npx)")
    p.add_argument(
        "--reasoning-effort",
        default="",
        help="Optional model_reasoning_effort override (supported on codex and codex-alpha only; rejected on agy/claude)",
    )
    p.add_argument("--limit", type=int, default=0, help="Optional max tasks from manifest (0 = all)")
    p.add_argument(
        "--max-prs",
        type=int,
        default=None,
        help="Hard cap on PRs evaluated (defaults to 8 for qualify* manifests, 0=unlimited otherwise)",
    )
    p.add_argument(
        "--max-total-tokens",
        type=int,
        default=0,
        help=(
            "Stop-before-next-trial token threshold (0 = unlimited; exits 3 on stop; "
            "external CLI backends cannot enforce mid-flight caps, so an in-flight trial may overshoot)"
        ),
    )
    p.add_argument(
        "--max-cost-usd",
        type=float,
        default=0.0,
        help=(
            "Approximate fail-closed stop-before-next-trial USD threshold (0 = unlimited; exits 3 on stop; "
            "external CLI backends cannot enforce mid-flight caps, so an in-flight trial may overshoot)"
        ),
    )
    p.add_argument(
        "--est-tokens-per-trial",
        type=int,
        default=0,
        help="Optional override for estimated token ceiling/reservation per trial in --dry-run and unknown-usage fallback (0 = arm default)",
    )
    p.add_argument(
        "--dry-run",
        action="store_true",
        help="Print planned trials and estimated token/cost ceilings without calling any LLM",
    )
    p.add_argument("--concurrency", type=int, default=2)
    p.add_argument("--timeout", type=int, default=240)
    p.add_argument("--resume", action="store_true")
    p.add_argument("--out", required=True, help="Output raw trial JSON path")
    p.add_argument("--trajectories-dir", default="/tmp/treedb_code_review_atif")
    return p.parse_args(argv)


def _open_checkpoint_temp(parent: Path):
    """Create a short-named temp file in `parent` independent of output basename length."""
    return tempfile.NamedTemporaryFile(
        mode="w",
        encoding="utf-8",
        dir=parent,
        prefix=".treedb-ckpt-",
        suffix=".tmp",
        delete=False,
    )


def _validate_out_path(raw_out: str, out_path: Path, *, dry_run: bool) -> None:
    """Validate `--out` before reading resume state or launching any paid backend work.

    Dry-run stays strictly read-only. Non-dry-run probes directory writability using the
    same short-named temporary file helper as `save_checkpoint` without altering existing files.
    """
    if (raw_out and raw_out.endswith(os.sep)) or (out_path.exists() and out_path.is_dir()):
        raise SystemExit(f"ERROR: --out path must be a file path, not a directory: {out_path}")
    if out_path.parent.exists() and not out_path.parent.is_dir():
        raise SystemExit(f"ERROR: --out parent path is not a directory: {out_path.parent}")
    if dry_run:
        return
    try:
        out_path.parent.mkdir(parents=True, exist_ok=True)
        with _open_checkpoint_temp(out_path.parent) as tf:
            probe_path = Path(tf.name)
        probe_path.unlink(missing_ok=True)
    except OSError as exc:
        raise SystemExit(f"ERROR: --out destination is not writable: {out_path} ({exc})")


def _check_quota_stop_reason(
    *,
    resumed_unknown_usage_reason: str,
    total_charged_tokens: int,
    max_total_tokens: int,
    total_charged_cost_usd: Decimal,
    max_cost_usd: Decimal,
) -> str:
    if resumed_unknown_usage_reason:
        return resumed_unknown_usage_reason
    if max_total_tokens > 0 and total_charged_tokens >= max_total_tokens:
        return (
            f"max_total_tokens stop-before-next-trial threshold reached "
            f"({total_charged_tokens} >= {max_total_tokens}; "
            f"CLI backends cannot enforce mid-flight caps)"
        )
    if max_cost_usd > 0 and total_charged_cost_usd >= max_cost_usd:
        return (
            f"max_cost_usd stop-before-next-trial threshold reached "
            f"(${float(total_charged_cost_usd):.4f} >= ${float(max_cost_usd):.4f}; "
            f"CLI backends cannot enforce mid-flight caps)"
        )
    return ""


def _format_dry_run_plan(
    *,
    manifest_path: str,
    arms: list[str],
    tasks: list[dict[str, Any]],
    work_items: list[tuple[str, dict[str, Any]]],
    cached_count: int,
    model: str,
    reasoning_effort: str,
    max_prs: int,
    max_total_tokens: int,
    max_cost_usd: Decimal,
    est_tokens_per_trial: int,
    cached_tokens: int = 0,
    cached_cost_usd: Decimal = Decimal("0"),
    known_stop_reason: str = "",
) -> str:
    est = estimate_plan_budget(work_items, model, est_tokens_per_trial=est_tokens_per_trial)
    eligible = 0 if known_stop_reason else est["planned_trials"]
    lines = [
        "DRY RUN (0 LLM calls, 0 checkouts, 0 daemons)",
        f"manifest={manifest_path}",
        f"model={model or '(default)'} effort={reasoning_effort or '(default)'}",
        f"arms={','.join(arms)}",
        f"tasks_selected={len(tasks)} max_prs={max_prs if max_prs > 0 else 'unlimited'}",
        f"cached_resume_skips={cached_count} cached_tokens={cached_tokens} "
        f"cached_cost_usd={float(cached_cost_usd):.4f} planned_trials={est['planned_trials']} "
        f"eligible_to_launch={eligible}",
        f"estimated_token_ceiling={est['estimated_token_ceiling']}",
        f"estimated_cost_ceiling_usd={est['estimated_cost_ceiling_usd']:.4f} "
        f"(matched_pricing={est['pricing_model_matched']}, "
        f"in=${est['pricing_input_per_1m_usd']:.2f}/1M, out=${est['pricing_output_per_1m_usd']:.2f}/1M)",
        f"quota_max_total_tokens={max_total_tokens if max_total_tokens > 0 else 'unlimited'} "
        f"quota_max_cost_usd={f'{float(max_cost_usd):.4f}' if max_cost_usd > 0 else 'unlimited'} "
        f"(stop-before-next-trial thresholds; CLI backends cannot enforce mid-flight caps)",
    ]
    if known_stop_reason:
        lines.append(f"quota_stop=true known_stop_reason={known_stop_reason}")
        lines.append(
            f"pending_tasks ({len(work_items)}, NOT eligible to launch due to known quota stop):"
        )
    for arm, task in work_items:
        lines.append(
            f"  - [{arm}] {task['task_id']} (est_tokens={estimate_max_trial_tokens(arm, est_tokens_per_trial)})"
        )
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    if args.max_total_tokens < 0:
        raise SystemExit("ERROR: --max-total-tokens must be >= 0")
    if not math.isfinite(args.max_cost_usd) or args.max_cost_usd < 0.0:
        raise SystemExit("ERROR: --max-cost-usd must be finite and >= 0")
    max_cost_usd_dec = _to_decimal_usd(args.max_cost_usd)
    if args.max_prs is not None and args.max_prs < 0:
        raise SystemExit("ERROR: --max-prs must be >= 0")
    if args.est_tokens_per_trial < 0:
        raise SystemExit("ERROR: --est-tokens-per-trial must be >= 0")
    if args.reasoning_effort and args.backend not in REASONING_EFFORT_BACKENDS:
        raise SystemExit(
            f"ERROR: --reasoning-effort={args.reasoning_effort!r} is only supported for backends "
            f"{', '.join(sorted(REASONING_EFFORT_BACKENDS))}, not {args.backend!r} "
            "(omit --reasoning-effort for model-only runs)"
        )
    out_path = Path(args.out)
    _validate_out_path(args.out, out_path, dry_run=args.dry_run)

    manifest = json.loads(Path(args.manifest).read_text(encoding="utf-8"))
    tasks: list[dict[str, Any]] = manifest.get("tasks") or []
    effective_max_prs = (
        args.max_prs
        if args.max_prs is not None
        else (DEFAULT_QUALIFY_MAX_PRS if is_qualify_manifest(args.manifest) else 0)
    )
    if effective_max_prs > 0:
        tasks = tasks[:effective_max_prs]
    if args.limit > 0:
        tasks = tasks[: args.limit]
    arms = [a.strip() for a in args.arms.split(",") if a.strip()]
    unknown_arms = [a for a in arms if a not in VALID_ARMS]
    if not arms or unknown_arms:
        raise SystemExit(
            f"ERROR: invalid --arms {unknown_arms!r}; valid arms: {', '.join(sorted(VALID_ARMS))}"
        )

    def _trial_usage_known_flags(t: dict[str, Any]) -> tuple[bool, bool]:
        measured_tok = int(t.get("total_tokens") or 0)
        charged_tok = max(int(t.get("budget_charged_tokens") or 0), measured_tok)
        measured_cost = _to_decimal_usd(t.get("cost_usd"))
        charged_cost = max(_to_decimal_usd(t.get("budget_charged_cost_usd")), measured_cost)
        is_unknown_flag = bool(t.get("usage_unknown"))
        if "token_usage_known" in t:
            token_known = bool(t["token_usage_known"]) and charged_tok > 0
        elif is_unknown_flag:
            # Never treat an estimated reservation on an unknown-usage trial as measured usage.
            token_known = False
        else:
            token_known = charged_tok > 0
        if "cost_usage_known" in t:
            cost_known = (bool(t["cost_usage_known"]) and charged_cost > 0) or (
                not is_unknown_flag and token_known
            )
        elif is_unknown_flag:
            cost_known = False
        else:
            cost_known = charged_cost > 0 or token_known
        return token_known, cost_known

    def _trial_budget_charge(t: dict[str, Any], arm_name: str = "") -> tuple[int, Decimal, bool]:
        raw_tok = max(int(t.get("budget_charged_tokens") or 0), int(t.get("total_tokens") or 0))
        known_cost = max(_to_decimal_usd(t.get("budget_charged_cost_usd")), _to_decimal_usd(t.get("cost_usd")))
        token_known, cost_known = _trial_usage_known_flags(t)
        missing_active_token = args.max_total_tokens > 0 and not token_known
        missing_active_cost = max_cost_usd_dec > 0 and not cost_known
        # Stop whenever usage required by an active cap is unknown, even if a reservation is positive.
        needs_stop = missing_active_token or missing_active_cost

        tok = raw_tok
        if tok <= 0 and (bool(t.get("usage_unknown")) or missing_active_token or (missing_active_cost and not cost_known)):
            tok = estimate_max_trial_tokens(arm_name or str(t.get("arm") or ""), args.est_tokens_per_trial)

        if known_cost > 0:
            # Preserve known provider/recorded USD independently of token reservations.
            cost = known_cost
        elif missing_active_cost or bool(t.get("usage_unknown")) or raw_tok > 0:
            cost = _to_decimal_usd(
                estimate_trial_cost_usd(
                    str(t.get("model") or args.model or ""),
                    int(t.get("input_tokens") or 0),
                    int(t.get("output_tokens") or 0),
                    reported_cost_usd=0.0,
                    total_tokens=tok,
                )
            )
        else:
            cost = Decimal("0")
        return tok, cost, needs_stop

    run_id = str(uuid.uuid4())
    prev_run_id = ""
    existing_by_arm: dict[str, dict[str, list[dict[str, Any]]]] = {}
    prior_budget_charges: list[dict[str, Any]] = []
    seen_prior_attempt_ids: set[str] = set()
    if args.resume and out_path.exists():
        prev = json.loads(out_path.read_text(encoding="utf-8"))
        prev_run_id = str(prev.get("run_id") or "")
        for entry in (prev.get("prior_budget_charges") or []):
            if isinstance(entry, dict):
                e_copy = dict(entry)
                aid = str(e_copy.get("attempt_id") or "").strip()
                if aid:
                    if aid in seen_prior_attempt_ids:
                        continue
                    seen_prior_attempt_ids.add(aid)
                prior_budget_charges.append(e_copy)
        for arm_name, tlist in (prev.get("arms") or {}).items():
            if not isinstance(tlist, list):
                continue
            by_tid: dict[str, list[dict[str, Any]]] = {}
            for t in tlist:
                if isinstance(t, dict):
                    tid_key = str((t.get("task") or {}).get("task_id") or "")
                    by_tid.setdefault(tid_key, []).append(t)
            existing_by_arm[arm_name] = by_tid

    results_by_arm: dict[str, list[dict[str, Any]]] = {a: [] for a in arms}
    lock = threading.Lock()

    work_items: list[tuple[str, dict[str, Any]]] = []
    reused_keys: set[tuple[str, str, int]] = set()
    cached_count = 0
    cached_tokens = 0
    cached_cost_usd = Decimal("0")
    resumed_unknown_usage_reason = ""
    for arm in arms:
        for task in tasks:
            tid = task["task_id"]
            candidates = existing_by_arm.get(arm, {}).get(tid) or []
            reused_idx: int | None = None
            for idx in range(len(candidates) - 1, -1, -1):
                if trial_matches_resume_identity(
                    candidates[idx],
                    arm=arm,
                    task=task,
                    backend=args.backend,
                    model=args.model,
                    treedb_bin=args.treedb_bin,
                    runner_bin=args.runner_bin,
                    reasoning_effort=args.reasoning_effort,
                ):
                    reused_idx = idx
                    break
            if reused_idx is not None:
                cached = candidates[reused_idx]
                reused_keys.add((arm, tid, reused_idx))
                results_by_arm[arm].append(cached)
                cached_count += 1
                c_tok, c_cost, c_needs_stop = _trial_budget_charge(cached, arm)
                cached_tokens += c_tok
                cached_cost_usd += c_cost
                if c_needs_stop and not resumed_unknown_usage_reason:
                    resumed_unknown_usage_reason = (
                        f"unknown_usage_stop: reused result [{arm}] {tid} lacks required usage "
                        f"counters for active quota (reserved {c_tok} tokens / ${c_cost:.4f})"
                    )
            else:
                work_items.append((arm, task))

    # Account for previously loaded prior_budget_charges under the active quota before appending new ones.
    for entry in prior_budget_charges:
        p_tok_known, p_cost_known = _trial_usage_known_flags(entry)
        p_tok, p_cost, p_needs_stop = _trial_budget_charge(entry, str(entry.get("arm") or ""))
        cached_tokens += p_tok
        cached_cost_usd += p_cost
        if p_needs_stop:
            entry.setdefault("token_usage_known", p_tok_known)
            entry.setdefault("cost_usage_known", p_cost_known)
            entry["budget_charged_tokens"] = p_tok
            entry["budget_charged_cost_usd"] = float(p_cost)
            entry["usage_unknown"] = True
            if not resumed_unknown_usage_reason:
                resumed_unknown_usage_reason = (
                    f"unknown_usage_stop: prior attempt [{entry.get('arm') or ''}] "
                    f"{entry.get('task_id') or ''} lacks required usage counters for active quota "
                    f"(reserved {p_tok} tokens / ${p_cost:.4f})"
                )

    # Preserve prior charged failed/unreused attempts against resumed budget without reusing them as results.
    for arm_name, by_tid in existing_by_arm.items():
        for tid_key, candidates in by_tid.items():
            for idx, prev_trial in enumerate(candidates):
                if (arm_name, tid_key, idx) in reused_keys:
                    continue
                aid = str(prev_trial.get("attempt_id") or "").strip()
                if aid and aid in seen_prior_attempt_ids:
                    continue
                p_tok_known, p_cost_known = _trial_usage_known_flags(prev_trial)
                p_tok, p_cost, p_needs_stop = _trial_budget_charge(prev_trial, arm_name)
                if p_tok > 0 or p_cost > 0 or p_needs_stop:
                    p_entry: dict[str, Any] = {
                        "attempt_id": aid,
                        "run_id": str(prev_trial.get("run_id") or prev_run_id or ""),
                        "arm": arm_name,
                        "task_id": tid_key,
                        "ok": bool(prev_trial.get("ok")),
                        "budget_charged_tokens": p_tok,
                        "budget_charged_cost_usd": float(p_cost),
                        "usage_unknown": bool(prev_trial.get("usage_unknown")) or p_needs_stop,
                        "token_usage_known": (
                            bool(prev_trial["token_usage_known"])
                            if "token_usage_known" in prev_trial
                            else p_tok_known
                        ),
                        "cost_usage_known": (
                            bool(prev_trial["cost_usage_known"])
                            if "cost_usage_known" in prev_trial
                            else p_cost_known
                        ),
                        "superseded": True,
                        "error": str(prev_trial.get("error") or ""),
                    }
                    for id_key in ("prompt_fp", "model", "reasoning_effort", "runner_bin", "treedb_bin_fp"):
                        id_val = prev_trial.get(id_key)
                        if id_val:
                            p_entry[id_key] = str(id_val)
                    if aid:
                        seen_prior_attempt_ids.add(aid)
                    prior_budget_charges.append(p_entry)
                    cached_tokens += p_tok
                    cached_cost_usd += p_cost
                    if p_needs_stop and not resumed_unknown_usage_reason:
                        resumed_unknown_usage_reason = (
                            f"unknown_usage_stop: prior attempt [{arm_name}] {tid_key} lacks required "
                            f"usage counters for active quota (reserved {p_tok} tokens / ${p_cost:.4f})"
                        )

    if args.dry_run:
        known_stop_reason = _check_quota_stop_reason(
            resumed_unknown_usage_reason=resumed_unknown_usage_reason,
            total_charged_tokens=cached_tokens,
            max_total_tokens=args.max_total_tokens,
            total_charged_cost_usd=cached_cost_usd,
            max_cost_usd=max_cost_usd_dec,
        )
        print(
            _format_dry_run_plan(
                manifest_path=args.manifest,
                arms=arms,
                tasks=tasks,
                work_items=work_items,
                cached_count=cached_count,
                model=args.model,
                reasoning_effort=args.reasoning_effort,
                max_prs=effective_max_prs,
                max_total_tokens=args.max_total_tokens,
                max_cost_usd=max_cost_usd_dec,
                est_tokens_per_trial=args.est_tokens_per_trial,
                cached_tokens=cached_tokens,
                cached_cost_usd=cached_cost_usd,
                known_stop_reason=known_stop_reason,
            )
        )
        return 0

    spent_tokens = 0
    spent_cost_usd = Decimal("0")
    reserved_tokens = 0
    reserved_cost_usd = Decimal("0")
    unknown_usage_trials = 0
    launched_trials = 0
    budget_stopped = False
    budget_stop_reason = ""

    def current_budget_summary() -> dict[str, Any]:
        return {
            "max_prs": effective_max_prs,
            "max_total_tokens": args.max_total_tokens,
            "max_cost_usd": float(max_cost_usd_dec),
            "cached_resume_skips": cached_count,
            "launched_trials": launched_trials,
            "planned_trials": len(work_items),
            "spent_tokens": spent_tokens,
            "reserved_tokens": reserved_tokens,
            "unknown_usage_trials": unknown_usage_trials,
            "cached_tokens": cached_tokens,
            "total_tokens": spent_tokens + cached_tokens,
            "spent_cost_usd": _quantize_usd(spent_cost_usd),
            "reserved_cost_usd": _quantize_usd(reserved_cost_usd),
            "cached_cost_usd": _quantize_usd(cached_cost_usd),
            "total_cost_usd": _quantize_usd(spent_cost_usd + cached_cost_usd),
            "budget_stopped": budget_stopped,
            "budget_stop_reason": budget_stop_reason,
        }

    def save_checkpoint() -> None:
        out_path.parent.mkdir(parents=True, exist_ok=True)
        payload = {
            "run_id": run_id,
            "resumed_from_run_id": prev_run_id,
            "manifest": args.manifest,
            "backend": args.backend,
            "model": args.model,
            "reasoning_effort": args.reasoning_effort,
            "budget_summary": current_budget_summary(),
            "prior_budget_charges": prior_budget_charges,
            "arms": results_by_arm,
        }
        tmp_path: Path | None = None
        try:
            with _open_checkpoint_temp(out_path.parent) as tf:
                tmp_path = Path(tf.name)
                tf.write(json.dumps(payload, indent=2) + "\n")
            os.replace(tmp_path, out_path)
        except Exception:
            if tmp_path is not None:
                try:
                    tmp_path.unlink(missing_ok=True)
                except OSError:
                    pass
            raise

    def _record_trial(arm: str, task: dict[str, Any], tr: dict[str, Any]) -> tuple[bool, int, Decimal]:
        nonlocal spent_tokens, spent_cost_usd, reserved_tokens, reserved_cost_usd, unknown_usage_trials
        t_tok = int(tr.get("total_tokens") or 0)
        t_in_tok = int(tr.get("input_tokens") or 0)
        t_out_tok = int(tr.get("output_tokens") or 0)
        t_reported_cost = _to_decimal_usd(tr.get("cost_usd"))
        token_known = (
            bool(tr["token_usage_known"]) if "token_usage_known" in tr else (t_tok > 0)
        )
        cost_known = (
            (bool(tr["cost_usage_known"]) or token_known)
            if "cost_usage_known" in tr
            else (t_reported_cost > 0 or t_tok > 0)
        )
        missing_active_token_cap = args.max_total_tokens > 0 and not token_known
        missing_active_cost_cap = max_cost_usd_dec > 0 and not cost_known
        usage_unknown = (
            bool(tr.get("usage_unknown"))
            or missing_active_token_cap
            or missing_active_cost_cap
            or (not bool(tr.get("ok")) and t_tok <= 0 and t_reported_cost <= 0)
        )
        if usage_unknown:
            charge_tok = max(t_tok, estimate_max_trial_tokens(arm, args.est_tokens_per_trial))
            charge_in = int(round(charge_tok * 0.8)) if t_in_tok <= 0 else t_in_tok
            charge_out = max(0, charge_tok - charge_in) if t_out_tok <= 0 else t_out_tok
            charge_cost = max(
                t_reported_cost,
                _to_decimal_usd(
                    estimate_trial_cost_usd(
                        args.model or str(tr.get("model") or ""),
                        charge_in,
                        charge_out,
                        reported_cost_usd=float(t_reported_cost),
                        total_tokens=charge_tok,
                    )
                ),
            )
            tr["usage_unknown"] = True
            tr["budget_charged_tokens"] = charge_tok
            tr["budget_charged_cost_usd"] = _quantize_usd(charge_cost)
        else:
            charge_tok = t_tok
            charge_cost = (
                t_reported_cost
                if t_reported_cost > 0
                else _to_decimal_usd(
                    estimate_trial_cost_usd(
                        args.model or str(tr.get("model") or ""),
                        t_in_tok,
                        t_out_tok,
                        reported_cost_usd=0.0,
                        total_tokens=t_tok,
                    )
                )
            )
        with lock:
            spent_tokens += charge_tok
            spent_cost_usd += charge_cost
            if usage_unknown:
                unknown_usage_trials += 1
                reserved_tokens += charge_tok
                reserved_cost_usd += charge_cost
            results_by_arm[arm].append(tr)
            save_checkpoint()
            suffix = " [UNKNOWN_USAGE_RESERVED]" if usage_unknown else ""
            print(
                f"[{arm}] {task['task_id']}: ok={tr['ok']} findings={len(tr['findings'])} "
                f"tokens={t_tok} charged={charge_tok} est_cost=${float(charge_cost):.4f} wall={tr['wall_seconds']}s{suffix}",
                flush=True,
            )
        return usage_unknown, charge_tok, charge_cost

    def _exec(item: tuple[str, dict[str, Any]]) -> tuple[bool, int, Decimal]:
        arm, task = item
        tr = run_single_trial(
            task=task,
            arm=arm,
            backend=args.backend,
            model=args.model,
            repos_dir=Path(args.repos_dir),
            treedb_bin=args.treedb_bin,
            traj_dir=Path(args.trajectories_dir),
            timeout_s=args.timeout,
            runner_bin=args.runner_bin,
            reasoning_effort=args.reasoning_effort,
        )
        tr.setdefault("attempt_id", str(uuid.uuid4()))
        tr.setdefault("run_id", run_id)
        tr.setdefault("prompt_fp", prompt_template_fingerprint(arm))
        return _record_trial(arm, task, tr)

    has_hard_cap = args.max_total_tokens > 0 or max_cost_usd_dec > 0
    if has_hard_cap:
        if args.concurrency > 1:
            print(
                f"NOTE: clamping --concurrency from {args.concurrency} to 1 to enforce hard budget guardrails.",
                flush=True,
            )
        for item in work_items:
            stop_reason = _check_quota_stop_reason(
                resumed_unknown_usage_reason=resumed_unknown_usage_reason,
                total_charged_tokens=spent_tokens + cached_tokens,
                max_total_tokens=args.max_total_tokens,
                total_charged_cost_usd=spent_cost_usd + cached_cost_usd,
                max_cost_usd=max_cost_usd_dec,
            )
            if stop_reason:
                budget_stopped = True
                budget_stop_reason = stop_reason
                print(f"BUDGET STOP: {budget_stop_reason}", flush=True)
                break
            launched_trials += 1
            usage_unknown, charge_tok, charge_cost = _exec(item)
            if usage_unknown:
                budget_stopped = True
                budget_stop_reason = (
                    f"unknown_usage_stop: launched trial [{item[0]}] {item[1]['task_id']} "
                    f"returned unknown token usage (charged conservative reservation "
                    f"{charge_tok} tokens / ${float(charge_cost):.4f})"
                )
                print(f"BUDGET STOP: {budget_stop_reason}", flush=True)
                break
    else:
        launched_trials = len(work_items)
        with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, args.concurrency)) as ex:
            futs = [ex.submit(_exec, it) for it in work_items]
            for fut in concurrent.futures.as_completed(futs):
                fut.result()

    save_checkpoint()
    return BUDGET_STOP_EXIT_CODE if budget_stopped else 0


if __name__ == "__main__":
    raise SystemExit(main())
