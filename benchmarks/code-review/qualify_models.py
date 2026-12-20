#!/usr/bin/env python3
"""Offline deterministic per-pass (model, effort) qualification suite (#545).

Computes Pass 1 / Pass 2 / Pass 3 qualification statuses (`QUALIFIED`,
`BORDERLINE`, `NOT_QUALIFIED`) directly from raw trial JSON files with zero
LLM calls, and supports `--dry-run` planning against `qualify_n8.json`.
"""

from __future__ import annotations

import argparse
import json
import math
import re
import sys
from collections import defaultdict
from pathlib import Path
from typing import Any, Sequence

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import judge as jg  # noqa: E402
import run_review_eval as rre  # noqa: E402

SCHEMA_VERSION = "1.0"
DEFAULT_MANIFEST = HERE / "manifests" / "qualify_n8.json"
DEFAULT_ARMS = "arm6_layered_ci_complement,arm7_with_go_vet"

STATUS_QUALIFIED = "QUALIFIED"
STATUS_BORDERLINE = "BORDERLINE"
STATUS_NOT_QUALIFIED = "NOT_QUALIFIED"

DEFAULT_THRESHOLDS: dict[str, dict[str, float]] = {
    "pass1": {
        "qualified_valid_json_rate": 0.95,
        "qualified_layer_coverage": 0.85,
        "qualified_claim_coverage": 0.80,
        "qualified_mean_tokens": 25_000.0,
        "borderline_valid_json_rate": 0.80,
        "borderline_layer_coverage": 0.60,
        "borderline_mean_tokens": 40_000.0,
    },
    "pass2": {
        "qualified_cross_file_recall": 0.75,
        "qualified_missing_test_recall": 0.67,
        "borderline_cross_file_recall": 0.50,
        "borderline_missing_test_recall": 0.33,
    },
    "pass3": {
        "qualified_clean_pr_fp_rate": 0.0,
        "qualified_fp_suppression_rate": 0.60,
        "qualified_tp_preservation_rate": 0.90,
        "borderline_clean_pr_fp_rate": 0.34,
        "borderline_fp_suppression_rate": 0.40,
        "borderline_tp_preservation_rate": 0.75,
    },
}


def _percentile(values: Sequence[float], pct: float) -> float:
    if not values:
        return 0.0
    ordered = sorted(values)
    rank = max(0, min(len(ordered) - 1, math.ceil((pct / 100.0) * len(ordered)) - 1))
    return round(float(ordered[rank]), 3)


def _is_finite_number(val: Any) -> bool:
    return isinstance(val, (int, float)) and not isinstance(val, bool) and math.isfinite(float(val))


def _is_valid_nonneg_int(val: Any) -> bool:
    """Return True iff `val` is a finite non-negative integer (rejects bools)."""
    if isinstance(val, bool):
        return False
    if isinstance(val, int):
        return val >= 0
    if isinstance(val, float):
        return math.isfinite(val) and val >= 0.0 and val.is_integer()
    return False


def _extract_valid_defender_counts(
    p3: dict[str, Any],
    *,
    is_clean: bool,
    findings_count: int,
) -> tuple[tuple[int, int] | None, tuple[int, int] | None]:
    """Validate Pass 3 Defender draft/kept telemetry before aggregation.

    Returns `((fp_drafts, fp_kept) | None, (tp_drafts, tp_kept) | None)`.
    Returns `(None, None)` if any present count is malformed or contradicts
    `draft_findings`, `is_clean`, or `len(findings)`.
    """
    if "defender_skipped" in p3 and not isinstance(p3["defender_skipped"], bool):
        return None, None
    if p3.get("defender_skipped") is True:
        # Defender was skipped: reject any contradictory draft/count telemetry;
        # valid zero-draft skips are credited separately by _is_valid_defender_skip.
        return None, None

    draft_findings: int | None = None
    if "draft_findings" in p3 and p3.get("draft_findings") is not None:
        raw_drafts = p3.get("draft_findings")
        if not _is_valid_nonneg_int(raw_drafts):
            return None, None
        draft_findings = int(raw_drafts)

    fp_pair: tuple[int, int] | None = None
    raw_fp_d = p3.get("false_positive_drafts")
    raw_fp_k = p3.get("false_positive_kept")
    if raw_fp_d is not None or raw_fp_k is not None:
        if not (_is_valid_nonneg_int(raw_fp_d) and _is_valid_nonneg_int(raw_fp_k)):
            return None, None
        fp_d, fp_k = int(raw_fp_d), int(raw_fp_k)
        if fp_k > fp_d:
            return None, None
        fp_pair = (fp_d, fp_k)

    tp_pair: tuple[int, int] | None = None
    raw_tp_d = p3.get("true_positive_drafts")
    raw_tp_k = p3.get("true_positive_kept")
    if raw_tp_d is not None or raw_tp_k is not None:
        if not (_is_valid_nonneg_int(raw_tp_d) and _is_valid_nonneg_int(raw_tp_k)):
            return None, None
        tp_d, tp_k = int(raw_tp_d), int(raw_tp_k)
        if tp_k > tp_d:
            return None, None
        tp_pair = (tp_d, tp_k)

    if fp_pair is None and tp_pair is None:
        return None, None

    if draft_findings is not None:
        if fp_pair is not None and tp_pair is not None:
            if fp_pair[0] + tp_pair[0] > draft_findings:
                return None, None
        elif fp_pair is not None and fp_pair[0] > draft_findings:
            return None, None
        elif tp_pair is not None and tp_pair[0] > draft_findings:
            return None, None

    if is_clean and tp_pair is not None and (tp_pair[0] != 0 or tp_pair[1] != 0):
        return None, None

    if fp_pair is not None and tp_pair is not None:
        if fp_pair[1] + tp_pair[1] != findings_count:
            return None, None
    elif fp_pair is not None and fp_pair[1] > findings_count:
        return None, None
    elif tp_pair is not None and tp_pair[1] > findings_count:
        return None, None

    return fp_pair, tp_pair


def _is_nonempty_structured_entry(entry: Any) -> bool:
    if isinstance(entry, str):
        return bool(entry.strip())
    if isinstance(entry, dict):
        return any(
            (isinstance(v, str) and bool(v.strip()))
            or _is_finite_number(v)
            or (isinstance(v, (list, dict)) and len(v) > 0)
            for v in entry.values()
        )
    return False


def _valid_entries(raw: Any) -> list[Any] | None:
    if not isinstance(raw, list):
        return None
    return [entry for entry in raw if _is_nonempty_structured_entry(entry)]


def _expected_task_count(
    task: dict[str, Any],
    *,
    count_keys: tuple[str, ...],
    list_keys: tuple[str, ...],
) -> float | None:
    for key in count_keys:
        val = task.get(key)
        if _is_finite_number(val) and float(val) > 0:
            return float(val)
    for key in list_keys:
        entries = _valid_entries(task.get(key))
        if entries:
            return float(len(entries))
    return None


def _compute_pass1_coverage(
    p1: dict[str, Any],
    task: dict[str, Any],
    *,
    entries_key: str,
    covered_key: str,
    task_count_keys: tuple[str, ...],
    task_list_keys: tuple[str, ...],
) -> float | None:
    """Compute bounded [0.0, 1.0] Pass 1 coverage against independent task expectations.

    Never uses self-reported `layers_total`/`claims_total` from the model reply as
    its own denominator, and never fabricates 1.0 from telemetry presence or bare lists.
    """
    valid = _valid_entries(p1.get(entries_key))
    raw_cov = p1.get(covered_key)
    task_total = _expected_task_count(task, count_keys=task_count_keys, list_keys=task_list_keys)
    if task_total is None:
        return None

    if _is_finite_number(raw_cov):
        cov = min(float(raw_cov), float(len(valid))) if valid is not None else float(raw_cov)
    elif valid is not None:
        cov = float(len(valid))
    else:
        return None
    return max(0.0, min(1.0, cov / task_total))


def _is_valid_defender_skip(p3: dict[str, Any] | None, *, findings_count: int = 0) -> bool:
    """Credit a zero-cost Defender skip only when explicitly skipped with zero drafts and findings."""
    if not isinstance(p3, dict):
        return False
    if p3.get("defender_skipped") is not True:
        return False
    if findings_count != 0:
        return False
    drafts = p3.get("draft_findings")
    if not (_is_valid_nonneg_int(drafts) and int(drafts) == 0):
        return False
    for key in (
        "kept_findings",
        "disproved_findings",
        "false_positive_drafts",
        "false_positive_kept",
        "true_positive_drafts",
        "true_positive_kept",
    ):
        val = p3.get(key)
        if val is not None and not (_is_valid_nonneg_int(val) and int(val) == 0):
            return False
    return True


def _fmt_rate(val: float | None) -> str:
    if val is None:
        return "n/a"
    return f"{val * 100:.1f}%"


def _is_missing_test_golden(golden: dict[str, Any]) -> bool:
    cat = str(golden.get("category") or "").strip().lower()
    lbl = str(golden.get("expected_label") or "").strip().upper()
    return cat == "test_gap" or lbl == "MISSING_TEST_PREDICTED_FAIL"


_KNOWN_CATEGORY_TOKENS: frozenset[str] = frozenset(
    jg.ALL_CATEGORIES
    | {
        "correctness",
        "logic",
        "runtime",
        "defect",
        "crash",
        "performance",
        "latency",
        "memory",
        "allocation",
        "testing",
        "test",
        "missing_test",
        "missing_test_predicted_fail",
        "missing_boundary_test",
        "doc",
        "docs",
        "documentation",
        "comment",
    }
)


def _has_usable_category(raw_cat: str) -> bool:
    c = raw_cat.strip().lower().replace("-", "_").replace(" ", "_")
    return bool(c) and c in _KNOWN_CATEGORY_TOKENS


def _is_missing_test_finding(finding: dict[str, Any]) -> bool:
    raw_cat = str(finding.get("category") or "")
    if _has_usable_category(raw_cat):
        return jg.normalize_category(raw_cat) == "test_gap"
    title = str(finding.get("title") or "").strip().upper()
    expl = str(finding.get("explanation") or "").strip().upper()
    return (
        "MISSING_TEST_PREDICTED_FAIL" in title
        or "MISSING_TEST_PREDICTED_FAIL" in expl
        or "MISSING REGRESSION TEST" in title
        or "MISSING TEST" in title
    )


_MATCH_STOPWORDS: frozenset[str] = frozenset(
    {
        # Common English function words (3+ chars).
        "the", "and", "for", "are", "but", "not", "you", "all", "any", "can",
        "had", "her", "was", "one", "our", "out", "get", "has", "him", "his",
        "how", "its", "may", "new", "now", "old", "see", "two", "way", "who",
        "did", "let", "put", "say", "she", "too", "use", "with", "this", "that",
        "from", "they", "will", "would", "there", "their", "what", "about",
        "which", "when", "make", "like", "time", "just", "know", "take", "into",
        "your", "good", "some", "could", "them", "other", "than", "then", "look",
        "only", "come", "over", "also", "back", "after", "used", "work", "first",
        "well", "even", "want", "because", "these", "give", "most", "more",
        "before", "without", "between", "under", "while", "where", "during",
        "still", "being", "been", "does", "done", "were", "have", "here", "both",
        "each", "such", "should", "must", "might", "needs", "need", "cannot",
        "never", "always", "already", "until", "unless", "though", "through",
        "across", "against", "within", "since", "above", "below", "instead",
        # Generic code-review boilerplate words that do not identify a defect.
        "error", "errors", "err", "return", "returns", "returning", "returned",
        "fail", "fails", "failed", "failing", "failure", "failures", "check",
        "checks", "checked", "missing", "empty", "null", "nil", "none", "true",
        "false", "value", "values", "name", "names", "file", "files", "line",
        "lines", "code", "function", "func", "method", "call", "calls", "called",
        "calling", "type", "struct", "field", "class", "bug", "issue", "fix",
        "add", "added", "adding", "remove", "removed", "reject", "invalid",
        "valid", "handling", "handle", "consider", "ensure", "verify",
        "verifying", "covering", "cover", "covers", "update", "updated",
        "updating", "test", "tests", "testing", "unit", "path", "paths", "data",
        "state", "record", "records", "entry", "entries", "row", "rows", "key",
        "keys", "item", "items", "list", "map", "set", "count", "size", "level",
        "current", "existing", "collection", "collections", "repo", "package",
        "module", "service", "handler", "result", "results", "response",
        "request", "input", "output", "param", "params", "arg", "args", "case",
        "logic", "behavior", "expected", "actual", "found", "cause", "causes",
        "causing", "allow", "allows", "allowing", "prevent", "prevents",
        "preventing", "run", "runs", "running", "pass", "passes", "passed",
        "using", "uses",
    }
)


def _distinctive_tokens(text: str, excluded: set[str] | None = None) -> set[str]:
    toks = {
        tok
        for tok in jg._token_set(text)
        if tok not in _MATCH_STOPWORDS and not tok.isdigit()
    }
    if excluded:
        toks -= excluded
    return toks


def _extract_code_identifiers(text: str, excluded: set[str] | None = None) -> set[str]:
    raw = text or ""
    idents: set[str] = set()
    for word in re.findall(r"[A-Za-z_][A-Za-z0-9_]*", raw):
        low = word.lower()
        if low in _MATCH_STOPWORDS:
            continue
        is_snake = "_" in word and len(word) >= 5
        is_camel = len(word) >= 6 and any(c.isupper() for c in word[1:]) and any(c.islower() for c in word)
        if is_snake or is_camel:
            idents.add(low)
    for hyph in re.findall(r"[A-Za-z][A-Za-z0-9]*(?:-[A-Za-z0-9]+)+", raw):
        if len(hyph) >= 8 and (hyph.count("-") >= 2 or any(c.isdigit() for c in hyph)):
            idents.add(hyph.lower())
    if excluded:
        idents -= excluded
    return idents


def _match_goldens_for_trial(
    golden_comments: list[dict[str, Any]],
    findings: list[dict[str, Any]],
    explicit_matched_indices: Sequence[int] | None = None,
) -> tuple[set[int], str]:
    """Return `(matched_golden_indices, match_mode)` deterministically without LLM calls.

    Requires defect-specific lexical evidence (distinctive non-stopword defect tokens
    and/or shared code identifiers) rather than generic same-file word overlap or
    zero-overlap category matches.
    """
    if not golden_comments:
        return set(), "none"
    if explicit_matched_indices is not None:
        valid = {int(i) for i in explicit_matched_indices if 0 <= int(i) < len(golden_comments)}
        return valid, "adjudicated"

    candidates: list[tuple[tuple[int, int, int, float], int, int]] = []
    for gi, g in enumerate(golden_comments):
        g_file = jg.normalize_rel_path(str(g.get("file") or ""))
        g_text = str(g.get("comment") or "")
        g_file_parts = {p.lower() for p in re.split(r"[/\.]+", g_file) if len(p) >= 3}
        g_tokens = _distinctive_tokens(g_text, excluded=g_file_parts)
        g_idents = _extract_code_identifiers(g_text, excluded=g_file_parts)
        g_is_test = _is_missing_test_golden(g)
        if not g_tokens and not g_idents:
            continue

        for fi, f in enumerate(findings):
            f_is_test = _is_missing_test_finding(f)
            if g_is_test != f_is_test:
                continue
            f_file = jg.normalize_rel_path(str(f.get("file") or ""))
            f_text = f"{f.get('title', '')} {f.get('explanation', '')}"
            f_tokens = _distinctive_tokens(f_text, excluded=g_file_parts)
            f_ev_syms: set[str] = set()
            for sym in f.get("evidence_symbols") or []:
                s = str(sym or "").strip().lower()
                if s:
                    f_ev_syms.add(s)
                    if "." in s:
                        f_ev_syms.add(s.rsplit(".", 1)[-1])
            f_idents = (_extract_code_identifiers(f_text, excluded=g_file_parts) | f_ev_syms) - g_file_parts

            same_file = bool(g_file and f_file and g_file == f_file)
            overlap = len(g_tokens & f_tokens)
            shared_idents = len(g_idents & f_idents)
            min_len = max(1, min(len(g_tokens), len(f_tokens))) if (g_tokens and f_tokens) else 1
            overlap_ratio = overlap / min_len if (g_tokens and f_tokens) else 0.0

            strong_lexical = overlap >= 3 and overlap_ratio >= 0.35
            same_file_specific = same_file and (
                (shared_idents >= 1 and overlap >= 2)
                or (overlap >= 3 and overlap_ratio >= 0.25)
            )
            missing_test_specific = (
                g_is_test
                and f_is_test
                and (
                    (same_file and overlap >= 2 and (shared_idents >= 1 or overlap_ratio >= 0.25))
                    or strong_lexical
                )
            )
            if strong_lexical or same_file_specific or missing_test_specific:
                rank = (shared_idents, 1 if same_file else 0, overlap, round(overlap_ratio, 4))
                candidates.append((rank, gi, fi))

    candidates.sort(reverse=True)
    matched: set[int] = set()
    used_findings: set[int] = set()
    for _, gi, fi in candidates:
        if gi in matched or fi in used_findings:
            continue
        matched.add(gi)
        used_findings.add(fi)
    return matched, "deterministic_lexical"


def _classify_pass1(
    *,
    valid_json_rate: float,
    layer_coverage: float | None,
    claim_coverage: float | None,
    mean_tokens: float,
    thresholds: dict[str, float],
) -> tuple[str, list[str]]:
    notes: list[str] = []
    has_layer = layer_coverage is not None
    has_claim = claim_coverage is not None
    if not has_layer and not has_claim:
        notes.append("missing pass1 layer/claim telemetry")
    elif not has_layer:
        notes.append("missing pass1 layer telemetry")
    elif not has_claim:
        notes.append("missing pass1 claim telemetry")

    if valid_json_rate < thresholds["borderline_valid_json_rate"]:
        notes.append("valid_json_rate below borderline floor")
        return STATUS_NOT_QUALIFIED, notes
    if mean_tokens > thresholds["borderline_mean_tokens"]:
        notes.append("mean_tokens (whole-trial proxy) exceeds borderline ceiling")
        return STATUS_NOT_QUALIFIED, notes
    if layer_coverage is not None and layer_coverage < thresholds["borderline_layer_coverage"]:
        notes.append("layer_coverage below borderline floor")
        return STATUS_NOT_QUALIFIED, notes

    if (
        has_layer
        and has_claim
        and valid_json_rate >= thresholds["qualified_valid_json_rate"]
        and layer_coverage >= thresholds["qualified_layer_coverage"]
        and claim_coverage >= thresholds["qualified_claim_coverage"]
        and mean_tokens <= thresholds["qualified_mean_tokens"]
    ):
        return STATUS_QUALIFIED, notes
    return STATUS_BORDERLINE, notes


def _classify_pass2(
    *,
    cross_file_recall: float | None,
    missing_test_recall: float | None,
    overall_defect_recall: float | None,
    thresholds: dict[str, float],
) -> tuple[str, list[str]]:
    notes: list[str] = []
    has_cross = cross_file_recall is not None
    has_mtest = missing_test_recall is not None
    primary = cross_file_recall if has_cross else overall_defect_recall
    if primary is None and not has_mtest:
        return STATUS_NOT_QUALIFIED, ["no bug tasks evaluated for pass2"]

    if not has_cross and not has_mtest:
        notes.append("missing cross_file_recall and missing_test_recall measurements")
    elif not has_cross:
        notes.append("missing cross_file_recall measurement")
    elif not has_mtest:
        notes.append("missing missing_test_recall measurement")

    if primary is not None and primary < thresholds["borderline_cross_file_recall"]:
        notes.append("cross_file_recall below borderline floor")
        return STATUS_NOT_QUALIFIED, notes
    if has_mtest and missing_test_recall < thresholds["borderline_missing_test_recall"]:
        notes.append("missing_test_recall below borderline floor")
        return STATUS_NOT_QUALIFIED, notes

    if (
        has_cross
        and has_mtest
        and cross_file_recall >= thresholds["qualified_cross_file_recall"]
        and missing_test_recall >= thresholds["qualified_missing_test_recall"]
    ):
        return STATUS_QUALIFIED, notes
    return STATUS_BORDERLINE, notes


def _classify_pass3(
    *,
    clean_pr_fp_rate: float | None,
    fp_suppression_rate: float | None,
    tp_preservation_rate: float | None,
    thresholds: dict[str, float],
) -> tuple[str, list[str]]:
    notes: list[str] = []
    has_fp = fp_suppression_rate is not None
    has_tp = tp_preservation_rate is not None
    if not has_fp and not has_tp:
        notes.append("missing pass3 defender draft/kept telemetry")
    elif not has_fp:
        notes.append("missing pass3 fp_suppression_rate telemetry")
    elif not has_tp:
        notes.append("missing pass3 tp_preservation_rate telemetry")
    if clean_pr_fp_rate is None:
        notes.append("no clean control PRs evaluated")

    if clean_pr_fp_rate is not None and clean_pr_fp_rate > thresholds["borderline_clean_pr_fp_rate"]:
        notes.append("clean_pr_fp_rate exceeds borderline ceiling")
        return STATUS_NOT_QUALIFIED, notes
    if fp_suppression_rate is not None and fp_suppression_rate < thresholds["borderline_fp_suppression_rate"]:
        notes.append("fp_suppression_rate below borderline floor")
        return STATUS_NOT_QUALIFIED, notes
    if tp_preservation_rate is not None and tp_preservation_rate < thresholds["borderline_tp_preservation_rate"]:
        notes.append("tp_preservation_rate below borderline floor")
        return STATUS_NOT_QUALIFIED, notes

    if (
        has_fp
        and has_tp
        and clean_pr_fp_rate is not None
        and clean_pr_fp_rate <= thresholds["qualified_clean_pr_fp_rate"]
        and fp_suppression_rate >= thresholds["qualified_fp_suppression_rate"]
        and tp_preservation_rate >= thresholds["qualified_tp_preservation_rate"]
    ):
        return STATUS_QUALIFIED, notes
    return STATUS_BORDERLINE, notes


def flatten_trial_records(payload: Any) -> list[dict[str, Any]]:
    """Accept raw `run_review_eval.py` output dicts or bare lists of trial dicts."""
    if isinstance(payload, list):
        return [t for t in payload if isinstance(t, dict)]
    if not isinstance(payload, dict):
        raise ValueError("trial input JSON must be an object or array")
    if isinstance(payload.get("trials"), list):
        default_model = str(payload.get("model") or "")
        default_effort = str(payload.get("reasoning_effort") or payload.get("effort") or "")
        out = []
        for t in payload["trials"]:
            if isinstance(t, dict):
                row = dict(t)
                row.setdefault("model", default_model)
                row.setdefault("reasoning_effort", default_effort)
                out.append(row)
        return out
    if isinstance(payload.get("arms"), dict):
        default_model = str(payload.get("model") or "")
        default_effort = str(payload.get("reasoning_effort") or payload.get("effort") or "")
        out = []
        for arm_name, tlist in payload["arms"].items():
            if not isinstance(tlist, list):
                continue
            for t in tlist:
                if isinstance(t, dict):
                    row = dict(t)
                    row.setdefault("arm", arm_name)
                    row.setdefault("model", default_model)
                    row.setdefault("reasoning_effort", default_effort)
                    out.append(row)
        return out
    raise ValueError("unrecognized trial JSON structure (expected 'arms' dict or 'trials' list)")


def extract_prior_budget_charges(payload: Any) -> list[dict[str, Any]]:
    """Extract top-level `prior_budget_charges` entries from resumed runner checkpoints."""
    if not isinstance(payload, dict):
        return []
    raw = payload.get("prior_budget_charges")
    if not isinstance(raw, list):
        return []
    return [dict(entry) for entry in raw if isinstance(entry, dict)]


def _dedupe_prior_charges(
    prior_budget_charges: Sequence[dict[str, Any]] | None,
) -> tuple[list[dict[str, Any]], set[str]]:
    """Deduplicate `prior_budget_charges` by non-empty `attempt_id` and return `(deduped, superseded_ids)`."""
    deduped: list[dict[str, Any]] = []
    index_by_attempt_id: dict[str, int] = {}
    superseded_ids: set[str] = set()
    for entry in prior_budget_charges or ():
        if not isinstance(entry, dict):
            continue
        aid = str(entry.get("attempt_id") or "").strip()
        if aid:
            superseded_ids.add(aid)
            if aid in index_by_attempt_id:
                prev_idx = index_by_attempt_id[aid]
                prev_e = deduped[prev_idx]
                prev_tok = float(prev_e.get("budget_charged_tokens") or 0) if _is_finite_number(prev_e.get("budget_charged_tokens")) else 0.0
                new_tok = float(entry.get("budget_charged_tokens") or 0) if _is_finite_number(entry.get("budget_charged_tokens")) else 0.0
                prev_cost = float(prev_e.get("budget_charged_cost_usd") or 0) if _is_finite_number(prev_e.get("budget_charged_cost_usd")) else 0.0
                new_cost = float(entry.get("budget_charged_cost_usd") or 0) if _is_finite_number(entry.get("budget_charged_cost_usd")) else 0.0
                if new_tok > prev_tok or new_cost > prev_cost:
                    deduped[prev_idx] = dict(entry)
                continue
            index_by_attempt_id[aid] = len(deduped)
        deduped.append(dict(entry))
    return deduped, superseded_ids


def _legacy_failed_charge_signature(rec: dict[str, Any], *, is_prior_entry: bool) -> tuple[str, str, str, int, float]:
    arm = str(rec.get("arm") or "")
    if is_prior_entry:
        tid = str(rec.get("task_id") or "")
    else:
        raw_task = rec.get("task") if isinstance(rec.get("task"), dict) else {}
        tid = str(raw_task.get("task_id") or rec.get("task_id") or "")
    err = str(rec.get("error") or "")
    raw_tok = rec.get("budget_charged_tokens") if is_prior_entry else (rec.get("budget_charged_tokens") or rec.get("total_tokens"))
    tok = int(float(raw_tok)) if (_is_finite_number(raw_tok) and float(raw_tok) > 0) else 0
    raw_cost = rec.get("budget_charged_cost_usd") if is_prior_entry else (rec.get("budget_charged_cost_usd") or rec.get("cost_usd"))
    cost = round(float(raw_cost), 4) if (_is_finite_number(raw_cost) and float(raw_cost) > 0) else 0.0
    return (arm, tid, err, tok, cost)


def _merge_prior_charge_onto_trial(trial: dict[str, Any], prior: dict[str, Any]) -> dict[str, Any]:
    """Return a shallow copy of `trial` preserving the maximum recorded budget charge from `prior`."""
    merged = dict(trial)
    p_tok = float(prior.get("budget_charged_tokens") or 0) if _is_finite_number(prior.get("budget_charged_tokens")) else 0.0
    t_tok = float(trial.get("budget_charged_tokens") or trial.get("total_tokens") or 0) if _is_finite_number(trial.get("budget_charged_tokens") or trial.get("total_tokens")) else 0.0
    if p_tok > t_tok:
        merged["budget_charged_tokens"] = int(p_tok)
    p_cost = float(prior.get("budget_charged_cost_usd") or 0) if _is_finite_number(prior.get("budget_charged_cost_usd")) else 0.0
    t_cost = float(trial.get("budget_charged_cost_usd") or trial.get("cost_usd") or 0) if _is_finite_number(trial.get("budget_charged_cost_usd") or trial.get("cost_usd")) else 0.0
    if p_cost > t_cost:
        merged["budget_charged_cost_usd"] = p_cost
    return merged


def _trial_identity_tuple(rec: dict[str, Any]) -> tuple[str, str, str, str]:
    """Return experiment identity fields used to avoid mixing superseded cross-revision successes."""
    effort = str(rec.get("reasoning_effort") or rec.get("effort") or "default").strip() or "default"
    return (
        str(rec.get("prompt_fp") or ""),
        effort,
        str(rec.get("runner_bin") or ""),
        str(rec.get("treedb_bin_fp") or ""),
    )


def _trial_slot_key(rec: dict[str, Any]) -> tuple[str, str, str, str]:
    """Return `(model, effort, arm, task_id)` grouping key for a trial record."""
    raw_task = rec.get("task") if isinstance(rec.get("task"), dict) else {}
    model = str(rec.get("model") or "unknown").strip() or "unknown"
    effort = str(rec.get("reasoning_effort") or rec.get("effort") or "default").strip() or "default"
    arm = str(rec.get("arm") or "").strip()
    tid = str(raw_task.get("task_id") or rec.get("task_id") or "").strip()
    return (model, effort, arm, tid)


def _build_active_identities_by_slot(
    trials: Sequence[dict[str, Any]],
    superseded_ids: set[str],
) -> dict[tuple[str, str, str, str], set[tuple[str, str, str, str]]]:
    """Index non-superseded trial identities by `(model, effort, arm, task_id)`."""
    active: dict[tuple[str, str, str, str], set[tuple[str, str, str, str]]] = defaultdict(set)
    for t in trials:
        aid = str(t.get("attempt_id") or "").strip()
        if aid and aid in superseded_ids:
            continue
        active[_trial_slot_key(t)].add(_trial_identity_tuple(t))
    return active


def _can_restore_superseded_ok(
    trial: dict[str, Any],
    active_by_slot: dict[tuple[str, str, str, str], set[tuple[str, str, str, str]]],
) -> bool:
    """Restore a superseded `ok=True` trial only if no active trial for the same slot has a conflicting identity."""
    active_ids = active_by_slot.get(_trial_slot_key(trial))
    if not active_ids:
        return True
    return _trial_identity_tuple(trial) in active_ids


def reconcile_checkpoint_payloads(
    payloads: Sequence[Any],
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Flatten and reconcile trials + `prior_budget_charges` across checkpoint payloads.

    Prevents double-counting when an older checkpoint snapshot and its resumed successor are
    scored together:
      - When stable `attempt_id` values are present, superseded failed attempts are dropped from
        the trial list (retained once in `prior_budget_charges`), and duplicated trials/charges
        with the same `attempt_id` are deduplicated.
      - When legacy snapshots lack `attempt_id`, overlapping `run_id` / `resumed_from_run_id`
        lineage or matching un-IDed failed-attempt charges across distinct files are rejected.
    """
    per_payload_trials: list[list[dict[str, Any]]] = []
    per_payload_priors: list[list[dict[str, Any]]] = []
    run_ids_by_idx: list[str] = []
    resumed_from_by_idx: list[str] = []

    for payload in payloads:
        trials = flatten_trial_records(payload)
        priors = extract_prior_budget_charges(payload)
        per_payload_trials.append(trials)
        per_payload_priors.append(priors)
        run_ids_by_idx.append(str(payload.get("run_id") or "").strip() if isinstance(payload, dict) else "")
        resumed_from_by_idx.append(
            str(payload.get("resumed_from_run_id") or "").strip() if isinstance(payload, dict) else ""
        )

    # Reject overlapping legacy snapshots lacking attempt_id values.
    if len(payloads) > 1:
        seen_run_ids: dict[str, int] = {}
        for idx, rid in enumerate(run_ids_by_idx):
            if not rid:
                continue
            if rid in seen_run_ids:
                other = seen_run_ids[rid]
                has_all_ids = all(str(t.get("attempt_id") or "").strip() for t in per_payload_trials[idx] + per_payload_trials[other]) and all(
                    str(p.get("attempt_id") or "").strip() for p in per_payload_priors[idx] + per_payload_priors[other]
                )
                if not has_all_ids:
                    raise ValueError(
                        f"overlapping checkpoint snapshots share run_id={rid!r} without stable attempt_id values; "
                        "pass only the latest resumed checkpoint"
                    )
            else:
                seen_run_ids[rid] = idx

        run_id_to_idx = {rid: idx for idx, rid in enumerate(run_ids_by_idx) if rid}
        for idx, parent_rid in enumerate(resumed_from_by_idx):
            if parent_rid and parent_rid in run_id_to_idx and run_id_to_idx[parent_rid] != idx:
                other = run_id_to_idx[parent_rid]
                has_all_ids = all(str(t.get("attempt_id") or "").strip() for t in per_payload_trials[idx] + per_payload_trials[other]) and all(
                    str(p.get("attempt_id") or "").strip() for p in per_payload_priors[idx] + per_payload_priors[other]
                )
                if not has_all_ids:
                    raise ValueError(
                        f"overlapping checkpoint snapshots (resumed_from_run_id={parent_rid!r}) lack stable "
                        "attempt_id values; pass only the latest resumed checkpoint"
                    )

        # Detect un-IDed failed trials in one file echoed in prior_budget_charges of another.
        unid_failed_sigs_by_idx: list[set[tuple[str, str, str, int, float]]] = []
        for trials in per_payload_trials:
            sigs: set[tuple[str, str, str, int, float]] = set()
            for t in trials:
                if not bool(t.get("ok")) and not str(t.get("attempt_id") or "").strip():
                    sigs.add(_legacy_failed_charge_signature(t, is_prior_entry=False))
            unid_failed_sigs_by_idx.append(sigs)
        for idx, priors in enumerate(per_payload_priors):
            for p in priors:
                if str(p.get("attempt_id") or "").strip():
                    continue
                if bool(p.get("ok")):
                    continue
                p_sig = _legacy_failed_charge_signature(p, is_prior_entry=True)
                if p_sig[3] == 0 and p_sig[4] == 0.0:
                    continue
                for other_idx, other_sigs in enumerate(unid_failed_sigs_by_idx):
                    if other_idx != idx and p_sig in other_sigs:
                        raise ValueError(
                            f"overlapping checkpoint snapshots detected for {p_sig[0]}/{p_sig[1]} "
                            "(failed attempt appears as both trial row and prior_budget_charges without attempt_id); "
                            "pass only the latest resumed checkpoint"
                        )

    all_priors_raw = [p for plist in per_payload_priors for p in plist]
    deduped_priors, superseded_ids = _dedupe_prior_charges(all_priors_raw)
    prior_by_attempt_id = {
        str(p.get("attempt_id") or "").strip(): p
        for p in deduped_priors
        if str(p.get("attempt_id") or "").strip()
    }

    active_by_slot = _build_active_identities_by_slot(
        [t for tlist in per_payload_trials for t in tlist],
        superseded_ids,
    )
    reconciled_trials: list[dict[str, Any]] = []
    seen_trial_ids: set[str] = set()
    kept_ok_attempt_ids: set[str] = set()
    for tlist in per_payload_trials:
        for t in tlist:
            aid = str(t.get("attempt_id") or "").strip()
            if aid:
                if aid in seen_trial_ids:
                    continue
                if aid in superseded_ids:
                    if not bool(t.get("ok")) or not _can_restore_superseded_ok(t, active_by_slot):
                        continue
                    # Preserve full successful trial evidence when a later checkpoint carries only its charge.
                    t = _merge_prior_charge_onto_trial(t, prior_by_attempt_id[aid])
                    kept_ok_attempt_ids.add(aid)
                seen_trial_ids.add(aid)
            reconciled_trials.append(t)

    filtered_priors = [
        p
        for p in deduped_priors
        if str(p.get("attempt_id") or "").strip() not in kept_ok_attempt_ids
    ]
    return reconciled_trials, filtered_priors


def _task_revision_mismatch_reason(raw_task: dict[str, Any], manifest_task: dict[str, Any]) -> str:
    """Return a non-empty reason if `raw_task` does not match pinned manifest repo/base_sha/head_sha."""
    mismatches: list[str] = []
    for field in ("repo", "base_sha", "head_sha"):
        expected = str(manifest_task.get(field) or "").strip()
        if not expected:
            continue
        actual = str(raw_task.get(field) or "").strip()
        if actual != expected:
            mismatches.append(f"{field}={actual or '<missing>'!r} != manifest {expected!r}")
    return "; ".join(mismatches)


def score_qualification_trials(
    trials: Sequence[dict[str, Any]],
    *,
    manifest: dict[str, Any] | None = None,
    thresholds: dict[str, dict[str, float]] | None = None,
    prior_budget_charges: Sequence[dict[str, Any]] | None = None,
) -> dict[str, Any]:
    """Deterministically score trials per `(model, effort)` across Pass 1, Pass 2, and Pass 3."""
    eff_thresholds = {
        k: dict(DEFAULT_THRESHOLDS[k]) | dict((thresholds or {}).get(k) or {})
        for k in ("pass1", "pass2", "pass3")
    }
    has_manifest = isinstance(manifest, dict) and isinstance(manifest.get("tasks"), list)
    manifest_tasks: dict[str, dict[str, Any]] = {}
    if has_manifest:
        for t in manifest.get("tasks") or []:
            if isinstance(t, dict) and t.get("task_id"):
                manifest_tasks[str(t["task_id"])] = t

    deduped_priors, superseded_attempt_ids = _dedupe_prior_charges(prior_budget_charges)
    prior_by_attempt_id = {
        str(p.get("attempt_id") or "").strip(): p
        for p in deduped_priors
        if str(p.get("attempt_id") or "").strip()
    }

    active_by_slot = _build_active_identities_by_slot(trials, superseded_attempt_ids)
    grouped: dict[tuple[str, str], list[dict[str, Any]]] = defaultdict(list)
    seen_trial_attempt_ids: set[str] = set()
    kept_ok_attempt_ids: set[str] = set()
    for t in trials:
        aid = str(t.get("attempt_id") or "").strip()
        if aid:
            if aid in seen_trial_attempt_ids:
                continue
            if aid in superseded_attempt_ids:
                if not bool(t.get("ok")) or not _can_restore_superseded_ok(t, active_by_slot):
                    continue
                t = _merge_prior_charge_onto_trial(t, prior_by_attempt_id[aid])
                kept_ok_attempt_ids.add(aid)
            seen_trial_attempt_ids.add(aid)
        model = str(t.get("model") or "unknown").strip() or "unknown"
        effort = str(t.get("reasoning_effort") or t.get("effort") or "default").strip() or "default"
        grouped[(model, effort)].append(t)

    deduped_priors = [
        p
        for p in deduped_priors
        if str(p.get("attempt_id") or "").strip() not in kept_ok_attempt_ids
    ]

    scorecard: list[dict[str, Any]] = []
    per_task: list[dict[str, Any]] = []
    mismatched_evidence: list[dict[str, Any]] = []
    out_of_manifest_evidence: list[dict[str, Any]] = []
    prior_charges_count = 0
    prior_charged_tokens = 0
    prior_charged_cost = 0.0
    for entry in deduped_priors:
        raw_tok = entry.get("budget_charged_tokens")
        p_tok = int(float(raw_tok)) if (_is_finite_number(raw_tok) and float(raw_tok) > 0) else 0
        raw_cost = entry.get("budget_charged_cost_usd")
        p_cost = float(raw_cost) if (_is_finite_number(raw_cost) and float(raw_cost) > 0) else 0.0
        if p_tok > 0 or p_cost > 0.0:
            prior_charges_count += 1
            prior_charged_tokens += p_tok
            prior_charged_cost += p_cost

    total_tokens_all = prior_charged_tokens
    total_cost_all = prior_charged_cost
    total_trials_all = 0
    total_clean_skipped = 0
    total_clean_prs = 0

    for (model, effort) in sorted(grouped.keys()):
        group = grouped[(model, effort)]
        n_trials = len(group)
        total_trials_all += n_trials

        valid_json_hits = 0
        layer_scores: list[float] = []
        claim_scores: list[float] = []
        walls: list[float] = []
        tokens_list: list[int] = []
        pass2_tokens_list: list[int] = []
        group_cost = 0.0

        cross_total = 0
        cross_hit = 0
        mtest_total = 0
        mtest_hit = 0
        all_gold_total = 0
        all_gold_hit = 0
        match_modes: set[str] = set()

        clean_total = 0
        clean_failed = 0
        clean_fp_prs = 0
        clean_skipped = 0
        saw_layer_telemetry = False
        saw_claim_telemetry = False
        draft_fps_total = 0
        kept_fps_total = 0
        draft_tps_total = 0
        kept_tps_total = 0
        saw_p3_fp_counts = False
        saw_p3_tp_counts = False
        group_tokens_total = 0
        row_mismatches: list[dict[str, Any]] = []
        row_out_of_manifest: list[dict[str, Any]] = []
        observed_task_ids: set[str] = set()
        observed_clean_ok_task_ids: set[str] = set()
        scored_trials = 0

        for tr in group:
            raw_task = tr.get("task") if isinstance(tr.get("task"), dict) else {}
            tid = str(raw_task.get("task_id") or tr.get("task_id") or "")
            manifest_task = manifest_tasks.get(tid)
            task = manifest_task or raw_task
            is_clean = bool(task.get("is_clean", False))
            golden_comments = list(task.get("golden_comments") or [])
            findings = list(tr.get("findings") or [])

            wall = float(tr.get("wall_seconds") or 0.0)
            tok = int(tr.get("budget_charged_tokens") or tr.get("total_tokens") or 0)
            in_tok = int(tr.get("input_tokens") or 0)
            out_tok = int(tr.get("output_tokens") or 0)
            est_cost = rre.estimate_trial_cost_usd(
                model,
                in_tok,
                out_tok,
                reported_cost_usd=float(tr.get("cost_usd") or 0.0),
                total_tokens=int(tr.get("total_tokens") or 0),
            )
            cost = max(float(tr.get("budget_charged_cost_usd") or 0.0), est_cost)
            group_tokens_total += tok
            group_cost += cost
            total_tokens_all += tok
            total_cost_all += cost

            if has_manifest and manifest_task is None:
                oom_rec = {
                    "model": model,
                    "effort": effort,
                    "task_id": tid,
                    "arm": str(tr.get("arm") or ""),
                    "reason": (
                        f"task_id={tid or '<missing>'!r} is not in manifest "
                        f"{(manifest or {}).get('manifest_name') or '<supplied>'!r}"
                    ),
                    "total_tokens": tok,
                    "estimated_cost_usd": round(cost, 4),
                }
                row_out_of_manifest.append(oom_rec)
                out_of_manifest_evidence.append(oom_rec)
                continue

            if manifest_task is not None:
                mismatch_reason = _task_revision_mismatch_reason(raw_task, manifest_task)
                if mismatch_reason:
                    mm_rec = {
                        "model": model,
                        "effort": effort,
                        "task_id": tid,
                        "arm": str(tr.get("arm") or ""),
                        "reason": mismatch_reason,
                        "total_tokens": tok,
                        "estimated_cost_usd": round(cost, 4),
                    }
                    row_mismatches.append(mm_rec)
                    mismatched_evidence.append(mm_rec)
                    continue

            if tid:
                observed_task_ids.add(tid)
            scored_trials += 1
            walls.append(wall)
            tokens_list.append(tok)

            p1 = tr.get("pass1") if isinstance(tr.get("pass1"), dict) else None
            if p1 is not None:
                is_valid = bool(p1.get("valid_json", tr.get("ok", False)))
                layer_cov = _compute_pass1_coverage(
                    p1,
                    task,
                    entries_key="change_layers",
                    covered_key="layers_covered",
                    task_count_keys=("expected_layers_total", "expected_layer_count"),
                    task_list_keys=("expected_layers",),
                )
                if layer_cov is not None:
                    saw_layer_telemetry = True
                    layer_scores.append(layer_cov)
                else:
                    layer_scores.append(0.0)
                claim_cov = _compute_pass1_coverage(
                    p1,
                    task,
                    entries_key="claim_ledger",
                    covered_key="claims_covered",
                    task_count_keys=("expected_claims_total", "expected_claim_count"),
                    task_list_keys=("expected_claims",),
                )
                if claim_cov is not None:
                    saw_claim_telemetry = True
                    claim_scores.append(claim_cov)
                else:
                    claim_scores.append(0.0)
            else:
                is_valid = bool(tr.get("ok", False))
                layer_scores.append(0.0)
                claim_scores.append(0.0)
            if is_valid:
                valid_json_hits += 1

            p2 = tr.get("pass2") if isinstance(tr.get("pass2"), dict) else None
            p2_tok = p2.get("tokens") if p2 is not None else None
            if _is_valid_nonneg_int(p2_tok) and int(p2_tok) > 0:
                pass2_tokens_list.append(int(p2_tok))

            if is_clean:
                if bool(tr.get("ok", False)):
                    clean_total += 1
                    total_clean_prs += 1
                    if tid:
                        observed_clean_ok_task_ids.add(tid)
                    if findings:
                        clean_fp_prs += 1
                else:
                    clean_failed += 1
            else:
                if not bool(tr.get("ok", False)):
                    matched: set[int] = set()
                    mode = "failed_trial"
                else:
                    # Only accept evaluator-provided top-level adjudication, never model-produced pass2 telemetry.
                    explicit = tr.get("matched_golden_indices")
                    matched, mode = _match_goldens_for_trial(
                        golden_comments,
                        findings,
                        explicit_matched_indices=explicit if isinstance(explicit, list) else None,
                    )
                if mode != "none":
                    match_modes.add(mode)
                for gi, gc in enumerate(golden_comments):
                    hit = gi in matched
                    all_gold_total += 1
                    if hit:
                        all_gold_hit += 1
                    if jg.is_cross_file_golden(gc):
                        cross_total += 1
                        if hit:
                            cross_hit += 1
                    if _is_missing_test_golden(gc):
                        mtest_total += 1
                        if hit:
                            mtest_hit += 1
                per_task.append(
                    {
                        "model": model,
                        "effort": effort,
                        "task_id": tid,
                        "arm": str(tr.get("arm") or ""),
                        "is_clean": False,
                        "golden_count": len(golden_comments),
                        "matched_count": len(matched),
                        "findings_count": len(findings),
                        "match_mode": mode,
                    }
                )

            p3 = tr.get("pass3") if isinstance(tr.get("pass3"), dict) else None
            is_defender_skip = bool(tr.get("ok", False)) and _is_valid_defender_skip(
                p3, findings_count=len(findings)
            )
            if p3 is not None and bool(tr.get("ok", False)):
                if is_clean and is_defender_skip:
                    clean_skipped += 1
                    total_clean_skipped += 1
                fp_pair, tp_pair = _extract_valid_defender_counts(
                    p3,
                    is_clean=is_clean,
                    findings_count=len(findings),
                )
                if fp_pair is not None:
                    saw_p3_fp_counts = True
                    draft_fps_total += fp_pair[0]
                    kept_fps_total += fp_pair[1]
                if tp_pair is not None:
                    saw_p3_tp_counts = True
                    draft_tps_total += tp_pair[0]
                    kept_tps_total += tp_pair[1]
            elif is_clean and not findings:
                # Without explicit Pass 3 telemetry we do not assume Defender skip.
                pass

            if is_clean:
                per_task.append(
                    {
                        "model": model,
                        "effort": effort,
                        "task_id": tid,
                        "arm": str(tr.get("arm") or ""),
                        "is_clean": True,
                        "ok": bool(tr.get("ok", False)),
                        "findings_count": len(findings),
                        "defender_skipped": is_defender_skip,
                    }
                )

        valid_json_rate = valid_json_hits / scored_trials if scored_trials else 0.0
        layer_coverage = (sum(layer_scores) / scored_trials) if (scored_trials and saw_layer_telemetry) else None
        claim_coverage = (sum(claim_scores) / scored_trials) if (scored_trials and saw_claim_telemetry) else None
        mean_tokens = (sum(tokens_list) / scored_trials) if scored_trials else 0.0
        p50_wall = _percentile(walls, 50)
        p95_wall = _percentile(walls, 95)

        p1_status, p1_notes = _classify_pass1(
            valid_json_rate=valid_json_rate,
            layer_coverage=layer_coverage,
            claim_coverage=claim_coverage,
            mean_tokens=mean_tokens,
            thresholds=eff_thresholds["pass1"],
        )

        cross_recall = (cross_hit / cross_total) if cross_total else None
        mtest_recall = (mtest_hit / mtest_total) if mtest_total else None
        overall_recall = (all_gold_hit / all_gold_total) if all_gold_total else None
        p2_status, p2_notes = _classify_pass2(
            cross_file_recall=cross_recall,
            missing_test_recall=mtest_recall,
            overall_defect_recall=overall_recall,
            thresholds=eff_thresholds["pass2"],
        )

        clean_fp_rate = (clean_fp_prs / clean_total) if clean_total else None
        clean_skip_rate = (clean_skipped / clean_total) if clean_total else None
        fp_supp_rate = (
            ((draft_fps_total - kept_fps_total) / draft_fps_total)
            if (saw_p3_fp_counts and draft_fps_total > 0)
            else None
        )
        tp_pres_rate = (
            (kept_tps_total / draft_tps_total)
            if (saw_p3_tp_counts and draft_tps_total > 0)
            else None
        )
        p3_status, p3_notes = _classify_pass3(
            clean_pr_fp_rate=clean_fp_rate,
            fp_suppression_rate=fp_supp_rate,
            tp_preservation_rate=tp_pres_rate,
            thresholds=eff_thresholds["pass3"],
        )

        expected_task_ids = sorted(manifest_tasks.keys())
        missing_task_ids = [t for t in expected_task_ids if t not in observed_task_ids]
        is_complete = len(missing_task_ids) == 0
        if not is_complete:
            incomplete_note = (
                f"incomplete checkpoint: missing {len(missing_task_ids)}/{len(expected_task_ids)} manifest tasks"
            )
            if p1_status == STATUS_QUALIFIED:
                p1_status = STATUS_BORDERLINE
            if p2_status == STATUS_QUALIFIED:
                p2_status = STATUS_BORDERLINE
            if p3_status == STATUS_QUALIFIED:
                p3_status = STATUS_BORDERLINE
            p1_notes.append(incomplete_note)
            p2_notes.append(incomplete_note)
            p3_notes.append(incomplete_note)

        expected_clean_task_ids = sorted(
            t_id for t_id, t_obj in manifest_tasks.items() if bool(t_obj.get("is_clean", False))
        )
        missing_clean_ok_task_ids = [
            t_id for t_id in expected_clean_task_ids if t_id not in observed_clean_ok_task_ids
        ]
        if missing_clean_ok_task_ids:
            if p3_status == STATUS_QUALIFIED:
                p3_status = STATUS_BORDERLINE
            p3_notes.append(
                f"missing successful clean-control results for "
                f"{len(missing_clean_ok_task_ids)}/{len(expected_clean_task_ids)} planned clean controls"
            )

        if scored_trials > 0 and len(pass2_tokens_list) < scored_trials:
            p2_notes.append(
                f"pass2.tokens unmeasured on {scored_trials - len(pass2_tokens_list)}/{scored_trials} trial(s) "
                "(whole-trial tokens remain in budget_summary only)"
            )

        if row_out_of_manifest:
            oom_note = (
                f"excluded {len(row_out_of_manifest)} out-of-manifest trial(s) from qualification credit "
                "(budget charges retained)"
            )
            p1_notes.append(oom_note)
            p2_notes.append(oom_note)
            p3_notes.append(oom_note)

        if row_mismatches:
            mm_note = (
                f"excluded {len(row_mismatches)} revision-mismatched trial(s) from qualification credit "
                "(budget charges retained)"
            )
            p1_notes.append(mm_note)
            p2_notes.append(mm_note)
            p3_notes.append(mm_note)

        scorecard.append(
            {
                "model": model,
                "effort": effort,
                "trials": n_trials,
                "complete": is_complete,
                "expected_tasks": len(expected_task_ids),
                "observed_tasks": len(observed_task_ids),
                "missing_task_ids": missing_task_ids,
                "revision_mismatches": row_mismatches,
                "out_of_manifest": row_out_of_manifest,
                "total_tokens": group_tokens_total,
                "estimated_cost_usd": round(group_cost, 4),
                "pass1": {
                    "status": p1_status,
                    "valid_json_rate": round(valid_json_rate, 4),
                    "layer_coverage": round(layer_coverage, 4) if layer_coverage is not None else None,
                    "claim_coverage": round(claim_coverage, 4) if claim_coverage is not None else None,
                    "p50_wall_seconds": p50_wall,
                    "p95_wall_seconds": p95_wall,
                    "mean_tokens": round(mean_tokens, 1),
                    "tokens_basis": "whole_trial_proxy",
                    "total_tokens": group_tokens_total,
                    "notes": p1_notes,
                },
                "pass2": {
                    "status": p2_status,
                    "cross_file_recall": round(cross_recall, 4) if cross_recall is not None else None,
                    "cross_file_hits": cross_hit,
                    "cross_file_total": cross_total,
                    "missing_test_recall": round(mtest_recall, 4) if mtest_recall is not None else None,
                    "missing_test_hits": mtest_hit,
                    "missing_test_total": mtest_total,
                    "overall_defect_recall": round(overall_recall, 4) if overall_recall is not None else None,
                    "pass2_tokens": sum(pass2_tokens_list) if pass2_tokens_list else None,
                    "pass2_tokens_measured_trials": len(pass2_tokens_list),
                    "match_modes": sorted(match_modes),
                    "notes": p2_notes,
                },
                "pass3": {
                    "status": p3_status,
                    "fp_suppression_rate": round(fp_supp_rate, 4) if fp_supp_rate is not None else None,
                    "clean_pr_fp_rate": round(clean_fp_rate, 4) if clean_fp_rate is not None else None,
                    "clean_pr_fp_count": clean_fp_prs,
                    "clean_pr_total": clean_total,
                    "clean_pr_failed_count": clean_failed,
                    "clean_pr_zero_cost_skip_rate": round(clean_skip_rate, 4) if clean_skip_rate is not None else None,
                    "tp_preservation_rate": round(tp_pres_rate, 4) if tp_pres_rate is not None else None,
                    "notes": p3_notes,
                },
            }
        )

    return {
        "schema_version": SCHEMA_VERSION,
        "manifest": (manifest or {}).get("manifest_name", ""),
        "thresholds": eff_thresholds,
        "budget_summary": {
            "total_trials": total_trials_all,
            "total_tokens": total_tokens_all,
            "estimated_cost_usd": round(total_cost_all, 4),
            "prior_budget_charges_count": prior_charges_count,
            "prior_budget_charged_tokens": prior_charged_tokens,
            "prior_budget_charged_cost_usd": round(prior_charged_cost, 4),
            "revision_mismatches_count": len(mismatched_evidence),
            "out_of_manifest_count": len(out_of_manifest_evidence),
            "clean_prs_evaluated": total_clean_prs,
            "clean_prs_defender_skipped": total_clean_skipped,
        },
        "scorecard": scorecard,
        "per_task": per_task,
        "mismatched_evidence": mismatched_evidence,
        "out_of_manifest_evidence": out_of_manifest_evidence,
    }


def render_markdown_report(report: dict[str, Any]) -> str:
    """Render Markdown per-pass `(model, effort)` qualification matrix + Budget Summary."""
    lines = [
        "# Model & Effort Qualification Matrix",
        "",
        f"Manifest: `{report.get('manifest') or 'unspecified'}`",
        "",
        "| Model | Effort | Trials | Pass 1 (Decompose) | Pass 2 (Audit) | Pass 3 (Defender) | Tokens | Est. USD |",
        "| --- | --- | ---: | --- | --- | --- | ---: | ---: |",
    ]
    for row in report.get("scorecard") or []:
        p1 = row["pass1"]
        p2 = row["pass2"]
        p3 = row["pass3"]
        p1_cell = (
            f"**{p1['status']}** (json={_fmt_rate(p1['valid_json_rate'])}, "
            f"layer={_fmt_rate(p1['layer_coverage'])}, claim={_fmt_rate(p1['claim_coverage'])}, "
            f"p50={p1['p50_wall_seconds']:.1f}s)"
        )
        p2_cell = (
            f"**{p2['status']}** (cross={_fmt_rate(p2['cross_file_recall'])}, "
            f"miss_test={_fmt_rate(p2['missing_test_recall'])})"
        )
        p3_cell = (
            f"**{p3['status']}** (fp_supp={_fmt_rate(p3['fp_suppression_rate'])}, "
            f"clean_fp={_fmt_rate(p3['clean_pr_fp_rate'])}, "
            f"tp_keep={_fmt_rate(p3['tp_preservation_rate'])}, "
            f"skip={_fmt_rate(p3['clean_pr_zero_cost_skip_rate'])})"
        )
        row_trials_cell = (
            f"{row['trials']}"
            if row.get("complete", True)
            else f"{row['trials']} (incomplete {row.get('observed_tasks', 0)}/{row.get('expected_tasks', 0)})"
        )
        lines.append(
            f"| `{row['model']}` | `{row['effort']}` | {row_trials_cell} | "
            f"{p1_cell} | {p2_cell} | {p3_cell} | {row['total_tokens']:,} | "
            f"${row['estimated_cost_usd']:.4f} |"
        )

    b = report.get("budget_summary") or {}
    lines.extend(
        [
            "",
            "## Budget Summary",
            f"- Total trials: **{b.get('total_trials', 0)}**",
            f"- Total tokens: **{b.get('total_tokens', 0):,}**",
            f"- Estimated cost (USD): **${float(b.get('estimated_cost_usd', 0.0)):.4f}**",
            f"- Clean-PR Defender zero-cost skips: **{b.get('clean_prs_defender_skipped', 0)} / {b.get('clean_prs_evaluated', 0)}**",
        ]
    )
    if (
        b.get("prior_budget_charges_count", 0)
        or b.get("prior_budget_charged_tokens", 0)
        or b.get("prior_budget_charged_cost_usd", 0.0)
    ):
        lines.append(
            f"- Prior-attempt budget charges (not counted as trials): "
            f"**{b.get('prior_budget_charges_count', 0)}** "
            f"({b.get('prior_budget_charged_tokens', 0):,} tokens, "
            f"${float(b.get('prior_budget_charged_cost_usd', 0.0)):.4f})"
        )

    notes_lines: list[str] = []
    for row in report.get("scorecard") or []:
        for pkey in ("pass1", "pass2", "pass3"):
            for note in row[pkey].get("notes") or []:
                notes_lines.append(f"- `{row['model']}` / `{row['effort']}` `{pkey}`: {note}")
    if notes_lines:
        lines.extend(["", "## Qualification Notes", *notes_lines])
    mismatched_ev = report.get("mismatched_evidence") or []
    if mismatched_ev:
        lines.extend(["", "## Revision-Mismatched Evidence (Charges Retained, Not Credited)"])
        for mm in mismatched_ev:
            lines.append(
                f"- `{mm.get('model')}` / `{mm.get('effort')}` `{mm.get('task_id')}` "
                f"({mm.get('total_tokens', 0):,} tokens, ${float(mm.get('estimated_cost_usd', 0.0)):.4f}): "
                f"{mm.get('reason', '')}"
            )
    out_of_manifest_ev = report.get("out_of_manifest_evidence") or []
    if out_of_manifest_ev:
        lines.extend(["", "## Out-of-Manifest Evidence (Charges Retained, Not Credited)"])
        for oom in out_of_manifest_ev:
            lines.append(
                f"- `{oom.get('model')}` / `{oom.get('effort')}` `{oom.get('task_id')}` "
                f"({oom.get('total_tokens', 0):,} tokens, ${float(oom.get('estimated_cost_usd', 0.0)):.4f}): "
                f"{oom.get('reason', '')}"
            )
    return "\n".join(lines) + "\n"


def render_dry_run_plan(
    *,
    manifest_path: Path,
    manifest: dict[str, Any],
    models: list[str],
    efforts: list[str],
    arms: list[str],
    max_prs: int,
    max_total_tokens: int,
    max_cost_usd: float,
    est_tokens_per_trial: int,
) -> str:
    tasks = list(manifest.get("tasks") or [])
    if max_prs > 0:
        tasks = tasks[:max_prs]
    combos = [(m, e) for m in models for e in efforts]
    total_trials = 0
    total_tokens = 0
    total_cost = 0.0
    lines = [
        "# DRY RUN — Quota-Bounded Model/Effort Qualification Plan",
        "",
        f"Manifest: `{manifest_path}` (`{len(tasks)}` PRs selected, max_prs=`{max_prs}`)",
        f"Arms: {', '.join(f'`{a}`' for a in arms)}",
        f"Models × Efforts: {len(combos)} combo(s)",
        "",
        "| Model | Effort | Planned Trials | Est. Token Ceiling | Est. Cost Ceiling (USD) |",
        "| --- | --- | ---: | ---: | ---: |",
    ]
    for model, effort in combos:
        work_items = [(arm, task) for arm in arms for task in tasks]
        est = rre.estimate_plan_budget(work_items, model, est_tokens_per_trial=est_tokens_per_trial)
        total_trials += est["planned_trials"]
        total_tokens += est["estimated_token_ceiling"]
        total_cost += est["estimated_cost_ceiling_usd"]
        lines.append(
            f"| `{model}` | `{effort}` | {est['planned_trials']} | "
            f"{est['estimated_token_ceiling']:,} | ${est['estimated_cost_ceiling_usd']:.4f} |"
        )
    lines.extend(
        [
            "",
            "## Budget Ceiling",
            f"- Total planned trials: **{total_trials}** (0 LLM calls executed)",
            f"- Total estimated token ceiling: **{total_tokens:,}** "
            f"(quota cap: `{max_total_tokens if max_total_tokens > 0 else 'unlimited'}`)",
            f"- Total estimated cost ceiling: **${total_cost:.4f}** "
            f"(quota cap: `{f'${max_cost_usd:.4f}' if max_cost_usd > 0 else 'unlimited'}`)",
            "",
            "## Selected Tasks",
        ]
    )
    for t in tasks:
        bucket = t.get("qual_bucket") or ("clean_control" if t.get("is_clean") else "bug")
        gc_cnt = len(t.get("golden_comments") or [])
        lines.append(f"- `{t['task_id']}` (`{bucket}`, golden_comments={gc_cnt})")
    return "\n".join(lines) + "\n"


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description="Offline per-pass (model, effort) qualification scorer and dry-run planner."
    )
    p.add_argument("--manifest", type=Path, default=DEFAULT_MANIFEST, help="Qualification manifest JSON")
    p.add_argument(
        "--input",
        nargs="*",
        default=[],
        help="Raw trial JSON file(s) from run_review_eval.py",
    )
    p.add_argument("--dry-run", action="store_true", help="Print planned matrix & token/cost ceiling (0 LLM calls)")
    p.add_argument("--models", default="gpt-6.2-medium", help="Comma-separated candidate models for --dry-run")
    p.add_argument("--efforts", default="medium", help="Comma-separated reasoning efforts for --dry-run")
    p.add_argument("--arms", default=DEFAULT_ARMS, help="Comma-separated arms for --dry-run")
    p.add_argument("--max-prs", type=int, default=8, help="PR cap for --dry-run (default: 8)")
    p.add_argument("--max-total-tokens", type=int, default=0, help="Quota token ceiling shown in --dry-run")
    p.add_argument("--max-cost-usd", type=float, default=0.0, help="Quota USD ceiling shown in --dry-run")
    p.add_argument("--est-tokens-per-trial", type=int, default=0, help="Optional per-trial ceiling override")
    p.add_argument("--thresholds-json", type=Path, help="Optional JSON overriding DEFAULT_THRESHOLDS")
    p.add_argument("--format", choices=["markdown", "json"], default="markdown")
    p.add_argument("--out-json", type=Path, help="Optional path to write JSON scorecard")
    p.add_argument("--out-md", type=Path, help="Optional path to write Markdown scorecard")
    return p.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    manifest: dict[str, Any] = {}
    if args.manifest and args.manifest.is_file():
        manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
    else:
        print(f"ERROR: manifest not found: {args.manifest}", file=sys.stderr)
        return 1

    if args.dry_run:
        models = [m.strip() for m in args.models.split(",") if m.strip()]
        efforts = [e.strip() for e in args.efforts.split(",") if e.strip()]
        arms = [a.strip() for a in args.arms.split(",") if a.strip()]
        unknown_arms = [a for a in arms if a not in rre.VALID_ARMS]
        if not models or not efforts or not arms or unknown_arms:
            print(
                f"ERROR: invalid --models/--efforts/--arms (unknown arms: {unknown_arms!r})",
                file=sys.stderr,
            )
            return 1
        md = render_dry_run_plan(
            manifest_path=args.manifest,
            manifest=manifest,
            models=models,
            efforts=efforts,
            arms=arms,
            max_prs=args.max_prs,
            max_total_tokens=args.max_total_tokens,
            max_cost_usd=args.max_cost_usd,
            est_tokens_per_trial=args.est_tokens_per_trial,
        )
        print(md, end="")
        if args.out_md:
            args.out_md.parent.mkdir(parents=True, exist_ok=True)
            args.out_md.write_text(md, encoding="utf-8")
        return 0

    if not args.input:
        print("ERROR: pass --input <trial.json ...> or --dry-run", file=sys.stderr)
        return 2

    payloads = [json.loads(Path(raw_path).read_text(encoding="utf-8")) for raw_path in args.input]
    try:
        all_trials, all_prior_charges = reconcile_checkpoint_payloads(payloads)
    except ValueError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    thresholds = None
    if args.thresholds_json:
        thresholds = json.loads(args.thresholds_json.read_text(encoding="utf-8"))

    report = score_qualification_trials(
        all_trials,
        manifest=manifest,
        thresholds=thresholds,
        prior_budget_charges=all_prior_charges,
    )
    md = render_markdown_report(report)
    if args.out_json:
        args.out_json.parent.mkdir(parents=True, exist_ok=True)
        args.out_json.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    if args.out_md:
        args.out_md.parent.mkdir(parents=True, exist_ok=True)
        args.out_md.write_text(md, encoding="utf-8")

    if args.format == "json":
        print(json.dumps(report, indent=2))
    else:
        print(md, end="")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
