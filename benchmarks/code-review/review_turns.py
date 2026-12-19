#!/usr/bin/env python3
"""Offline turn, tool-transport, and cached-token accounting for Pi reviews.

Separates model generation requests from tool RPCs/logical calls while keeping
streaming memory bounded by releasing per-turn pending tool state on turn close.
Consumes ``review_cost.py`` (``index``, ``totals``, ``cache_delta``) as-is for
qualifiable receipt reconciliation.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
import time
import tracemalloc
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any, Iterable, Iterator

THIS_DIR = Path(__file__).resolve().parent
if str(THIS_DIR) not in sys.path:
    sys.path.insert(0, str(THIS_DIR))

import review_cost  # noqa: E402

SCHEMA_VERSION = "treedb.review_turns.v1"
SMALL_READ_MAX_LINES = 60

def _infer_requested_lines(tool_name: str, args: Any) -> int | None:
    if normalize_tool_category(tool_name) != "G" or not isinstance(args, dict):
        return None
    paths = args.get("paths")
    if isinstance(paths, list) and paths:
        total = 0
        for item in paths:
            if not isinstance(item, dict):
                return None
            s = _nonneg_int(item.get("start_line"))
            e = _nonneg_int(item.get("end_line"))
            if s is None or e is None or s < 1 or e < s:
                return None
            total += e - s + 1
        return total if total > 0 else None
    s = _nonneg_int(args.get("start_line"))
    e = _nonneg_int(args.get("end_line"))
    if s is not None and e is not None and s >= 1 and e >= s:
        return e - s + 1
    return None

TOOL_CATEGORY_MAP = {
    "review_context": "R",
    "mcp__treedb__review_context": "R",
    "get_file_context": "G",
    "mcp__treedb__get_file_context": "G",
    "search_code": "S",
    "mcp__treedb__search_code": "S",
    "find_symbol": "F",
    "mcp__treedb__find_symbol": "F",
    "phrase_search": "P",
    "mcp__treedb__phrase_search": "P",
    "code_graph": "C",
    "mcp__treedb__code_graph": "C",
    "list_files": "L",
    "mcp__treedb__list_files": "L",
    "batch_query": "B",
    "mcp__treedb__batch_query": "B",
}

_HEADER_556_RE = re.compile(r"^([A-Za-z0-9._-]+)\s+(sha256:[a-f0-9]{64})$")
_ROW_556_RE = re.compile(
    r"^(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s+([0-9]+(?:\.[0-9]+)?(?:e[+-]?\d+)?)\s+([A-Za-z-]+)$"
)


def _dec(val: Any) -> Decimal | None:
    if val is None or isinstance(val, bool):
        return None
    try:
        d = Decimal(str(val))
    except InvalidOperation:
        return None
    if not d.is_finite():
        return None
    return d


def _nonneg_int(val: Any) -> int | None:
    if type(val) is not int or val < 0:
        return None
    return val


def _ts_ms(val: Any) -> int | None:
    if type(val) is int and val >= 0:
        return val
    if isinstance(val, float) and val >= 0:
        return int(val)
    return None


def normalize_tool_category(tool_name: str | None, explicit: str | None = None) -> str:
    if isinstance(explicit, str) and explicit.strip():
        return explicit.strip()
    if not isinstance(tool_name, str) or not tool_name.strip():
        return "other"
    name = tool_name.strip()
    if name in TOOL_CATEGORY_MAP:
        return TOOL_CATEGORY_MAP[name]
    short = name.rsplit("__", 1)[-1]
    return TOOL_CATEGORY_MAP.get(short, "other")


def _infer_batch_width(tool_name: str | None, args: Any) -> int:
    if not isinstance(args, dict):
        return 1
    short = (tool_name or "").rsplit("__", 1)[-1]
    if short == "get_file_context" and isinstance(args.get("paths"), list) and args["paths"]:
        return len(args["paths"])
    if short == "find_symbol":
        for key in ("names", "symbols", "paths"):
            if isinstance(args.get(key), list) and args[key]:
                return len(args[key])
    if short == "code_graph" and isinstance(args.get("symbols"), list) and args["symbols"]:
        return len(args["symbols"])
    if short == "phrase_search" and isinstance(args.get("phrases"), list) and args["phrases"]:
        return len(args["phrases"])
    if short == "search_code" and isinstance(args.get("queries"), list) and args["queries"]:
        return len(args["queries"])
    if short == "batch_query" and isinstance(args.get("queries"), list) and args["queries"]:
        return len(args["queries"])
    return 1


def _infer_bounded(tool_name: str | None, args: Any) -> bool:
    if not isinstance(args, dict):
        return False
    short = (tool_name or "").rsplit("__", 1)[-1]
    if short == "get_file_context":
        return _nonneg_int(args.get("max_bytes")) is not None and args["max_bytes"] > 0
    if short == "review_context":
        return True
    return False


def _extract_verified_intervals(raw_items: Any) -> list[dict[str, Any]]:
    if not isinstance(raw_items, list):
        return []
    out: list[dict[str, Any]] = []
    for item in raw_items:
        if not isinstance(item, dict):
            continue
        path = item.get("path")
        start = _nonneg_int(item.get("start_line"))
        end = _nonneg_int(item.get("end_line"))
        ref = item.get("ref") or "head"
        if isinstance(path, str) and path.strip() and start is not None and end is not None and 1 <= start <= end:
            out.append({"path": path.strip(), "ref": str(ref), "start_line": start, "end_line": end})
    return out


def _extract_tool_result_metadata(result: Any) -> dict[str, Any]:
    """Extract only structured verification/interval/spill flags; drop raw text."""
    meta: dict[str, Any] = {
        "spill": False,
        "bounded": None,
        "verified": False,
        "source_read": False,
        "visible_intervals": [],
        "logical_calls": None,
    }
    if not isinstance(result, dict):
        return meta
    details = result.get("details") if isinstance(result.get("details"), dict) else result
    if isinstance(details, dict):
        if details.get("spill") is True or details.get("spilled") is True:
            meta["spill"] = True
        if isinstance(details.get("bounded"), bool):
            meta["bounded"] = details["bounded"]
        if details.get("verified") is True or details.get("review_verified") is True:
            meta["verified"] = True
        if details.get("source_read") is True:
            meta["source_read"] = True
        if _nonneg_int(details.get("logical_calls")) is not None:
            meta["logical_calls"] = details["logical_calls"]
        intervals = _extract_verified_intervals(
            details.get("visible_intervals") or details.get("verified_intervals")
        )
        if intervals:
            meta["visible_intervals"] = intervals
            meta["verified"] = True
            meta["source_read"] = True
    return meta


def convert_pi_events(
    events: Iterable[dict[str, Any]],
    *,
    run_id: str = "pi-run",
    default_cost_source: str = "pi_estimate",
    meta: dict[str, Any] | None = None,
) -> Iterator[dict[str, Any]]:
    """Convert Pi ``--mode json`` event dicts into ``treedb.review_turns.v1`` records.

    Raw prompt, response, secret, and machine-path fields are never emitted.
    """
    if meta:
        header = dict(meta)
        header["schema"] = SCHEMA_VERSION
        header["type"] = "run_meta"
        header.setdefault("run_id", run_id)
        yield header
    else:
        yield {"schema": SCHEMA_VERSION, "type": "run_meta", "run_id": run_id}

    ordinal = 0
    pending_args: dict[str, tuple[int, bool]] = {}
    for ev in events:
        if not isinstance(ev, dict):
            continue
        ev_type = ev.get("type")
        if ev_type == "message_end":
            msg = ev.get("message")
            if not isinstance(msg, dict):
                continue
            role = msg.get("role")
            if role == "assistant":
                pending_args.clear()
                ordinal += 1
                usage = msg.get("usage") if isinstance(msg.get("usage"), dict) else {}
                cost_obj = usage.get("cost") if isinstance(usage.get("cost"), dict) else {}
                cost_src = str(usage.get("cost_source") or usage.get("costSource") or "").strip()
                total_from_provider = bool(cost_obj.get("totalFromProvider") is True or cost_obj.get("total_from_provider") is True)
                if not cost_src and total_from_provider:
                    cost_src = "provider_total"
                provider_usd = usage.get("provider_usd")
                pi_est = usage.get("pi_estimate_usd")
                if cost_obj.get("total") is not None:
                    if cost_src == "provider_total" and provider_usd is None:
                        provider_usd = str(cost_obj["total"])
                    elif pi_est is None:
                        pi_est = str(cost_obj["total"])
                if not cost_src:
                    cost_src = "provider_total" if provider_usd is not None else default_cost_source
                out_usage: dict[str, Any] = {
                    "input": usage.get("input"),
                    "cache_read": usage.get("cacheRead") if "cacheRead" in usage else usage.get("cache_read"),
                    "cache_write": usage.get("cacheWrite") if "cacheWrite" in usage else usage.get("cache_write"),
                    "output": usage.get("output"),
                    "reasoning": usage.get("reasoning"),
                    "cost_source": cost_src,
                }
                if provider_usd is not None:
                    out_usage["provider_usd"] = str(provider_usd)
                if pi_est is not None:
                    out_usage["pi_estimate_usd"] = str(pi_est)
                turn_rec: dict[str, Any] = {
                    "schema": SCHEMA_VERSION,
                    "type": "assistant_turn",
                    "run_id": run_id,
                    "request_ordinal": ordinal,
                    "stop_reason": msg.get("stopReason") or msg.get("stop_reason") or "",
                    "usage": out_usage,
                }
                ts = _ts_ms(msg.get("timestamp")) or _ts_ms(ev.get("timestamp"))
                if ts is not None:
                    turn_rec["timestamp_ms"] = ts
                dur = _nonneg_int(msg.get("durationMs"))
                if dur is not None:
                    turn_rec["duration_ms"] = dur
                yield turn_rec
        elif ev_type == "tool_execution_start":
            call_id = ev.get("toolCallId") or ev.get("call_id")
            tool_name = ev.get("toolName") or ev.get("tool_name") or ""
            args = ev.get("args")
            bw = _infer_batch_width(tool_name, args)
            bounded = _infer_bounded(tool_name, args)
            req_lines = _infer_requested_lines(tool_name, args)
            if isinstance(call_id, str) and call_id:
                pending_args[call_id] = (bw, bounded)
            rec: dict[str, Any] = {
                "schema": SCHEMA_VERSION,
                "type": "tool_start",
                "run_id": run_id,
                "call_id": call_id,
                "parent_call_id": ev.get("parentToolCallId") or ev.get("parent_call_id"),
                "tool_name": tool_name,
                "tool_category": normalize_tool_category(tool_name),
                "batch_width": bw,
                "bounded": bounded,
            }
            if req_lines is not None:
                rec["requested_lines"] = req_lines
            ts = _ts_ms(ev.get("timestamp"))
            if ts is not None:
                rec["timestamp_ms"] = ts
            yield rec
        elif ev_type == "tool_execution_end":
            call_id = ev.get("toolCallId") or ev.get("call_id")
            tool_name = ev.get("toolName") or ev.get("tool_name") or ""
            bw, bounded_start = pending_args.pop(call_id, (1, False)) if isinstance(call_id, str) else (1, False)
            rmeta = _extract_tool_result_metadata(ev.get("result"))
            bounded = rmeta["bounded"] if rmeta["bounded"] is not None else bounded_start
            logical = rmeta["logical_calls"] if rmeta["logical_calls"] is not None else bw
            rec = {
                "schema": SCHEMA_VERSION,
                "type": "tool_end",
                "run_id": run_id,
                "call_id": call_id,
                "parent_call_id": ev.get("parentToolCallId") or ev.get("parent_call_id"),
                "tool_name": tool_name,
                "tool_category": normalize_tool_category(tool_name),
                "is_error": bool(ev.get("isError", False)),
                "spill": bool(rmeta["spill"]),
                "bounded": bool(bounded),
                "logical_calls": logical,
                "rpc_calls": 1,
                "verified": bool(rmeta["verified"]) and not bool(ev.get("isError", False)),
                "source_read": bool(rmeta["source_read"]) and not bool(ev.get("isError", False)),
                "visible_intervals": rmeta["visible_intervals"] if not bool(ev.get("isError", False)) else [],
            }
            ts = _ts_ms(ev.get("timestamp"))
            if ts is not None:
                rec["timestamp_ms"] = ts
            dur = _nonneg_int(ev.get("durationMs"))
            if dur is not None:
                rec["duration_ms"] = dur
            yield rec


def _union_intervals_ms(spans: list[tuple[int, int]]) -> int:
    if not spans:
        return 0
    ordered = sorted(spans)
    total = 0
    cur_s, cur_e = ordered[0]
    for s, e in ordered[1:]:
        if s <= cur_e:
            if e > cur_e:
                cur_e = e
        else:
            total += cur_e - cur_s
            cur_s, cur_e = s, e
    total += cur_e - cur_s
    return total


def _merge_line_intervals(existing: list[tuple[int, int]], start: int, end: int) -> tuple[list[tuple[int, int]], int]:
    """Return updated sorted disjoint [start, end] intervals and newly overlapped line count."""
    overlap = 0
    for s, e in existing:
        lo = max(s, start)
        hi = min(e, end)
        if lo <= hi:
            overlap += hi - lo + 1
    combined = sorted(existing + [(start, end)])
    merged: list[tuple[int, int]] = []
    for s, e in combined:
        if merged and s <= merged[-1][1] + 1:
            merged[-1] = (merged[-1][0], max(merged[-1][1], e))
        else:
            merged.append((s, e))
    return merged, overlap


class _RunAccumulator:
    def __init__(self, run_id: str) -> None:
        self.run_id = run_id
        self.meta: dict[str, Any] = {}
        self.count_only = False
        self.requests = 0
        self.billed_requests = 0
        self.usage_requests = 0
        self.expected_ordinal = 1

        self.input_tokens = 0
        self.cache_read = 0
        self.cache_write = 0
        self.output_tokens = 0
        self.reasoning_tokens = 0
        self.other_output = 0
        self.total_prompt = 0
        self.peak_prompt = 0

        self.provider_usd = Decimal("0")
        self.pi_estimate_usd = Decimal("0")
        self.has_provider_usd = False
        self.has_pi_estimate_usd = False
        self.cost_sources: set[str] = set()

        self.request_cache_reads: list[tuple[int, int, str]] = []
        self.per_request: list[dict[str, Any]] = []

        self.tool_using_turns = 0
        self.final_turns = 0
        self.single_tool_turns = 0
        self.multi_tool_turns = 0
        self.small_single_read_turns = 0
        self.turn_single_small_read = False
        self.rpc_calls = 0
        self.logical_calls = 0
        self.nested_calls = 0
        self.nested_verified_calls = 0
        self.verified_calls = 0
        self.source_reads = 0
        self.bounded_requests = 0
        self.spills = 0
        self.nested_spills = 0
        self.error_retries = 0
        self.repeated_intervals = 0
        self.elapsed_tool_union_ms = 0
        self.missing_timing = False
        self.tool_category_counts: dict[str, int] = {}

        self.seen_call_ids: set[str] = set()
        self.visible_by_key: dict[tuple[str, str], list[tuple[int, int]]] = {}
        self.non_qualifiable_reasons: list[str] = []

        # Per-turn bounded state (released on turn boundary).
        self.active_turn_open = False
        self.active_turn_stop = ""
        self.pending_tools: dict[str, dict[str, Any]] = {}
        self.turn_completed_spans: list[tuple[int, int]] = []
        self.turn_rpc_calls = 0
        self.max_pending_tools = 0
        self.last_stop_reason = ""

    def _flag_non_qualifiable(self, reason: str) -> None:
        if reason not in self.non_qualifiable_reasons:
            self.non_qualifiable_reasons.append(reason)

    def _close_turn(self) -> None:
        if not self.active_turn_open:
            return
        if self.pending_tools:
            self._flag_non_qualifiable("unclosed_tool_call")
            self.pending_tools.clear()
        if self.turn_rpc_calls > 0:
            self.tool_using_turns += 1
            if self.turn_rpc_calls == 1:
                self.single_tool_turns += 1
                if self.turn_single_small_read:
                    self.small_single_read_turns += 1
            else:
                self.multi_tool_turns += 1
        elif self.active_turn_stop == "stop":
            self.final_turns += 1
        self.elapsed_tool_union_ms += _union_intervals_ms(self.turn_completed_spans)
        self.turn_completed_spans.clear()
        self.turn_rpc_calls = 0
        self.turn_single_small_read = False
        self.active_turn_open = False

    def handle_event(self, ev: dict[str, Any]) -> None:
        ev_type = ev.get("type")
        if ev_type == "run_meta":
            for k, v in ev.items():
                if k in ("schema", "type", "raw_text", "raw_prompt", "raw_response"):
                    continue
                self.meta[k] = v
            if ev.get("count_only") is True:
                self.count_only = True
                self._flag_non_qualifiable("count_only_replay")
            return

        if ev_type == "assistant_turn":
            self._close_turn()
            self.active_turn_open = True
            self.requests += 1
            ord_val = _nonneg_int(ev.get("request_ordinal"))
            if ord_val is None or ord_val != self.expected_ordinal:
                self._flag_non_qualifiable("mismatched_or_duplicate_request_ordinal")
            self.expected_ordinal += 1

            stop_reason = str(ev.get("stop_reason") or "")
            self.active_turn_stop = stop_reason
            self.last_stop_reason = stop_reason

            usage = ev.get("usage")
            if not isinstance(usage, dict):
                self._flag_non_qualifiable("missing_usage")
                return

            cost_src = str(usage.get("cost_source") or "unknown").strip() or "unknown"
            self.cost_sources.add(cost_src)
            p_usd = _dec(usage.get("provider_usd"))
            pi_usd = _dec(usage.get("pi_estimate_usd"))
            if pi_usd is not None and pi_usd >= 0:
                self.pi_estimate_usd += pi_usd
                self.has_pi_estimate_usd = True
            if cost_src == "provider_total" and p_usd is not None and p_usd > 0:
                self.provider_usd += p_usd
                self.has_provider_usd = True
                self.billed_requests += 1
            else:
                if p_usd is not None and p_usd > 0:
                    if cost_src == "pi_estimate":
                        self.pi_estimate_usd += p_usd
                        self.has_pi_estimate_usd = True
                    else:
                        self.provider_usd += p_usd
                        self.has_provider_usd = True
                self._flag_non_qualifiable("missing_provider_charge")

            inp = _nonneg_int(usage.get("input"))
            cr = _nonneg_int(usage.get("cache_read"))
            cw = _nonneg_int(usage.get("cache_write"))
            out = _nonneg_int(usage.get("output"))
            reas = _nonneg_int(usage.get("reasoning"))
            if None in (inp, cr, cw, out, reas):
                self._flag_non_qualifiable("negative_or_missing_token_counts")
                return
            if reas > out:
                self._flag_non_qualifiable("reasoning_exceeds_output")
                return

            other_out = out - reas
            prompt_t = inp + cr + cw
            self.input_tokens += inp
            self.cache_read += cr
            self.cache_write += cw
            self.output_tokens += out
            self.reasoning_tokens += reas
            self.other_output += other_out
            self.total_prompt += prompt_t
            if prompt_t > self.peak_prompt:
                self.peak_prompt = prompt_t

            if prompt_t > 0 and out > 0:
                self.usage_requests += 1
            else:
                self._flag_non_qualifiable("incomplete_usage_tokens")

            self.request_cache_reads.append((ord_val or self.requests, cr, stop_reason))
            if ev.get("count_only") is True:
                self.count_only = True
                self._flag_non_qualifiable("count_only_replay")
                seq = str(ev.get("tool_seq") or "-")
                if seq != "-":
                    self.turn_rpc_calls += len(seq)
                    self.rpc_calls += len(seq)
                    self.logical_calls += len(seq)
                    for ch in seq:
                        self.tool_category_counts[ch] = self.tool_category_counts.get(ch, 0) + 1
                self.missing_timing = True
            return

        if ev_type == "tool_start":
            if not self.active_turn_open:
                self._flag_non_qualifiable("tool_without_assistant_turn")
                return
            call_id = ev.get("call_id")
            if not isinstance(call_id, str) or not call_id.strip():
                self._flag_non_qualifiable("missing_call_id")
                return
            if call_id in self.seen_call_ids:
                self._flag_non_qualifiable("duplicate_call_id")
                return
            self.seen_call_ids.add(call_id)
            ts = _ts_ms(ev.get("timestamp_ms"))
            if ts is None:
                self.missing_timing = True
            self.pending_tools[call_id] = {
                "start_ms": ts,
                "parent_call_id": ev.get("parent_call_id"),
                "tool_category": normalize_tool_category(ev.get("tool_name"), ev.get("tool_category")),
                "batch_width": _nonneg_int(ev.get("batch_width")) or 1,
                "bounded": bool(ev.get("bounded", False)),
                "requested_lines": _nonneg_int(ev.get("requested_lines")),
            }
            if len(self.pending_tools) > self.max_pending_tools:
                self.max_pending_tools = len(self.pending_tools)
            return

        if ev_type == "tool_end":
            if not self.active_turn_open:
                self._flag_non_qualifiable("tool_without_assistant_turn")
                return
            call_id = ev.get("call_id")
            if not isinstance(call_id, str) or call_id not in self.pending_tools:
                self._flag_non_qualifiable("mismatched_tool_end")
                return
            started = self.pending_tools.pop(call_id)
            parent_id = ev.get("parent_call_id") or started["parent_call_id"]
            cat = normalize_tool_category(ev.get("tool_name"), ev.get("tool_category") or started["tool_category"])
            self.tool_category_counts[cat] = self.tool_category_counts.get(cat, 0) + 1

            end_ts = _ts_ms(ev.get("timestamp_ms"))
            start_ts = started["start_ms"]
            dur = _nonneg_int(ev.get("duration_ms"))
            if start_ts is not None and end_ts is not None and end_ts >= start_ts:
                self.turn_completed_spans.append((start_ts, end_ts))
            elif start_ts is not None and dur is not None:
                self.turn_completed_spans.append((start_ts, start_ts + dur))
            else:
                self.missing_timing = True

            is_nested = bool(parent_id)
            if is_nested:
                self.nested_calls += 1
            else:
                self.turn_rpc_calls += 1
                rpc_inc = _nonneg_int(ev.get("rpc_calls"))
                self.rpc_calls += rpc_inc if rpc_inc is not None else 1
                logical_inc = _nonneg_int(ev.get("logical_calls"))
                eff_logical = logical_inc if logical_inc is not None else started["batch_width"]
                req_lines = _nonneg_int(ev.get("requested_lines"))
                if req_lines is None:
                    req_lines = started.get("requested_lines")
                if self.turn_rpc_calls == 1 and cat == "G" and eff_logical == 1 and req_lines is not None and 0 < req_lines <= SMALL_READ_MAX_LINES:
                    self.turn_single_small_read = True
                else:
                    self.turn_single_small_read = False
                self.logical_calls += logical_inc if logical_inc is not None else started["batch_width"]

            if bool(ev.get("bounded", started["bounded"])):
                self.bounded_requests += 1
            if bool(ev.get("spill", False)):
                if is_nested:
                    self.nested_spills += 1
                else:
                    self.spills += 1
            is_err = bool(ev.get("is_error", False))
            if is_err:
                self.error_retries += 1
            else:
                if ev.get("verified") is True:
                    if is_nested:
                        self.nested_verified_calls += 1
                    else:
                        self.verified_calls += 1
                if not is_nested and ev.get("source_read") is True:
                    self.source_reads += 1
                for iv in _extract_verified_intervals(ev.get("visible_intervals")):
                    key = (iv["path"], iv["ref"])
                    prev = self.visible_by_key.get(key, [])
                    merged, overlap = _merge_line_intervals(prev, iv["start_line"], iv["end_line"])
                    if overlap > 0:
                        self.repeated_intervals += 1
                    self.visible_by_key[key] = merged
            return

    def finalize(self, baseline_rates: dict[str, Any] | None = None) -> dict[str, Any]:
        self._close_turn()
        if self.requests == 0:
            self._flag_non_qualifiable("no_requests")
        if self.cache_read <= 0:
            self._flag_non_qualifiable("zero_cache_read")
        if self.last_stop_reason != "stop":
            self._flag_non_qualifiable("incomplete_final_stop")
        if self.other_output <= 0:
            self._flag_non_qualifiable("missing_visible_other_output")
        if self.billed_requests != self.requests or self.usage_requests != self.requests:
            self._flag_non_qualifiable("incomplete_provider_requests")

        unique_lines = sum(
            sum(e - s + 1 for s, e in spans)
            for spans in self.visible_by_key.values()
        )
        unique_intervals = sum(len(spans) for spans in self.visible_by_key.values())
        if not self.count_only:
            if self.source_reads == 0:
                self._flag_non_qualifiable("missing_verified_source_reads")
            if self.verified_calls != self.rpc_calls:
                self._flag_non_qualifiable("unverified_top_level_calls")
            if self.rpc_calls > 0 and self.source_reads >= self.rpc_calls:
                self._flag_non_qualifiable("source_reads_must_be_less_than_calls")
            if self.spills > self.rpc_calls:
                self._flag_non_qualifiable("spills_exceed_calls")
            if self.meta.get("review_verified") is not True:
                self._flag_non_qualifiable("review_not_verified")

        n_req = len(self.request_cache_reads)
        half = n_req // 2
        early_cache = sum(cr for _, cr, _ in self.request_cache_reads[:half])
        late_cache = sum(cr for _, cr, _ in self.request_cache_reads[half:])
        last_8_cache = sum(cr for _, cr, _ in self.request_cache_reads[-8:])
        odd_intermediate = sum(
            cr
            for ord_val, cr, stop in self.request_cache_reads
            if ord_val >= 3 and ord_val % 2 == 1 and ord_val < n_req
        )

        qualifiable = (not self.count_only) and (len(self.non_qualifiable_reasons) == 0)

        out: dict[str, Any] = {
            "run_id": self.run_id,
            "meta": self.meta,
            "count_only": self.count_only,
            "qualifiable": qualifiable,
            "non_qualifiable_reasons": list(self.non_qualifiable_reasons),
            "requests": self.requests,
            "billed_requests": self.billed_requests,
            "usage_requests": self.usage_requests,
            "tool_using_turns": self.tool_using_turns,
            "final_turns": self.final_turns,
            "single_tool_turns": self.single_tool_turns,
            "multi_tool_turns": self.multi_tool_turns,
            "small_single_read_turns": self.small_single_read_turns,
            "rpc_calls": self.rpc_calls,
            "logical_calls": self.logical_calls,
            "nested_calls": self.nested_calls,
            "nested_verified_calls": self.nested_verified_calls,
            "nested_spills": self.nested_spills,
            "calls_per_turn": round(self.rpc_calls / self.requests, 4) if self.requests else 0.0,
            "calls_per_tool_turn": round(self.rpc_calls / self.tool_using_turns, 4) if self.tool_using_turns else 0.0,
            "verified_calls": self.verified_calls,
            "source_reads": self.source_reads,
            "bounded_requests": self.bounded_requests,
            "spills": self.spills,
            "error_retries": self.error_retries,
            "repeated_intervals": self.repeated_intervals,
            "elapsed_tool_union_ms": self.elapsed_tool_union_ms,
            "missing_timing": self.missing_timing,
            "input": self.input_tokens,
            "cache_read": self.cache_read,
            "cache_write": self.cache_write,
            "output": self.output_tokens,
            "reasoning": self.reasoning_tokens,
            "other_output": self.other_output,
            "total_prompt": self.total_prompt,
            "peak_prompt": self.peak_prompt,
            "cache_per_request": round(self.cache_read / self.requests, 4) if self.requests else 0.0,
            "early_late_cache_concentration": {
                "early_requests": half,
                "early_cache_read": early_cache,
                "late_requests": n_req - half,
                "late_cache_read": late_cache,
                "late_share": round(late_cache / self.cache_read, 4) if self.cache_read else 0.0,
                "last_8_cache_read": last_8_cache,
            },
            "visible_coverage": {
                "unique_intervals": unique_intervals,
                "unique_lines": unique_lines,
                "paths_count": len(self.visible_by_key),
            },
            "tool_categories": dict(sorted(self.tool_category_counts.items())),
            "provider_usd": str(self.provider_usd) if self.has_provider_usd else None,
            "pi_estimate_usd": str(self.pi_estimate_usd) if self.has_pi_estimate_usd else None,
            "cost_sources": sorted(self.cost_sources),
            "final_stop": self.last_stop_reason,
            "max_pending_tools": self.max_pending_tools,
            "counterfactual_alternate_requests": {
                "label": "counterfactual_sensitivity_only_never_delete_turns_in_production",
                "odd_intermediate_cache_read": odd_intermediate,
                "caveats": [
                    "ignores causal dependencies between turns",
                    "ignores changed prefix cache misses and downstream reasoning shifts",
                ],
            },
        }
        if baseline_rates:
            norm, excluded_cw = _compute_rate_normalized_usd(
                self.input_tokens, self.cache_read, self.cache_write, self.output_tokens, baseline_rates
            )
            if norm is not None:
                out["rate_normalized_usd"] = str(norm)
                if excluded_cw > 0:
                    out["rate_normalized_excluded_cache_write_tokens"] = excluded_cw
        return out


def _compute_rate_normalized_usd(
    inp: int, cache_read: int, cache_write: int, output: int, rates: dict[str, Any]
) -> tuple[Decimal | None, int]:
    r_in = _dec(rates.get("input_per_m"))
    r_cr = _dec(rates.get("cache_read_per_m"))
    r_out = _dec(rates.get("output_per_m"))
    if None in (r_in, r_cr, r_out):
        return None, 0
    r_cw = _dec(rates.get("cache_write_per_m")) if "cache_write_per_m" in rates else None
    million = Decimal("1000000")
    total = Decimal(inp) * r_in + Decimal(cache_read) * r_cr + Decimal(output) * r_out
    excluded_cw = 0
    if cache_write > 0:
        if r_cw is not None:
            total += Decimal(cache_write) * r_cw
        else:
            excluded_cw = cache_write
    return total / million, excluded_cw


def summarize_stream(
    stream: Iterable[str],
    *,
    baseline_rates: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Stream JSONL ``treedb.review_turns.v1`` records with bounded per-turn memory."""
    accumulators: dict[str, _RunAccumulator] = {}
    default_run_id = "default"
    for line in stream:
        text = line.strip()
        if not text:
            continue
        ev = json.loads(text)
        if not isinstance(ev, dict):
            raise ValueError("expected JSON object per JSONL line")
        run_id = str(ev.get("run_id") or default_run_id)
        if ev.get("type") == "run_meta" and ev.get("run_id"):
            default_run_id = run_id
        acc = accumulators.get(run_id)
        if acc is None:
            acc = _RunAccumulator(run_id)
            accumulators[run_id] = acc
        acc.handle_event(ev)

    runs = [acc.finalize(baseline_rates=baseline_rates) for acc in accumulators.values()]
    by_case: dict[str, list[dict[str, Any]]] = {}
    for r in runs:
        case_name = str(r["meta"].get("case") or r["run_id"])
        by_case.setdefault(case_name, []).append(r)

    cases_summary = {}
    for case_name, items in by_case.items():
        total_req = sum(x["requests"] for x in items)
        total_cr = sum(x["cache_read"] for x in items)
        cases_summary[case_name] = {
            "runs": len(items),
            "requests": total_req,
            "tool_using_turns": sum(x["tool_using_turns"] for x in items),
            "multi_tool_turns": sum(x["multi_tool_turns"] for x in items),
            "rpc_calls": sum(x["rpc_calls"] for x in items),
            "logical_calls": sum(x["logical_calls"] for x in items),
            "cache_read": total_cr,
            "cache_per_request": round(total_cr / total_req, 4) if total_req else 0.0,
            "input": sum(x["input"] for x in items),
            "total_prompt": sum(x["total_prompt"] for x in items),
            "qualifiable_runs": sum(1 for x in items if x["qualifiable"]),
        }

    return {
        "schema": SCHEMA_VERSION,
        "runs_count": len(runs),
        "runs": runs,
        "cases": cases_summary,
    }


def to_cost_receipt(run: dict[str, Any]) -> dict[str, Any]:
    """Convert a qualifiable run summary into a ``review_cost.py`` receipt and validate it."""
    if run.get("count_only"):
        raise ValueError("cannot promote count-only replay to a qualifiable receipt")
    if not run.get("qualifiable"):
        reasons = ", ".join(run.get("non_qualifiable_reasons") or ["unqualifiable"])
        raise ValueError(f"run {run.get('run_id')} is not qualifiable: {reasons}")
    meta = dict(run.get("meta") or {})
    receipt = dict(meta)
    receipt.update({
        "calls": run["rpc_calls"],
        "verified": run["verified_calls"],
        "source_reads": run["source_reads"],
        "overflows": run["spills"],
        "requests": run["requests"],
        "billed_requests": run["billed_requests"],
        "usage_requests": run["usage_requests"],
        "input": run["input"],
        "cache_read": run["cache_read"],
        "cache_write": run["cache_write"],
        "reasoning": run["reasoning"],
        "other_output": run["other_output"],
        "usd": run["provider_usd"],
    })
    review_cost.index([receipt])
    return receipt


def import_556_text(
    text: str,
    *,
    baseline_rates: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Import sanitized per-request counters from #556 as count-only diagnostic records."""
    lines: list[str] = []
    cur_run: str | None = None
    cur_digest: str | None = None
    for raw in text.splitlines():
        s = raw.strip()
        if not s:
            continue
        hm = _HEADER_556_RE.match(s)
        if hm:
            cur_run, cur_digest = hm.group(1), hm.group(2)
            lines.append(json.dumps({
                "schema": SCHEMA_VERSION,
                "type": "run_meta",
                "run_id": cur_run,
                "case": cur_run,
                "evidence_digest": cur_digest,
                "count_only": True,
            }))
            continue
        rm = _ROW_556_RE.match(s)
        if rm and cur_run:
            ordinal = int(rm.group(1))
            uncached = int(rm.group(2))
            cache_read = int(rm.group(3))
            output_incl = int(rm.group(4))
            reasoning = int(rm.group(5))
            usd_str = rm.group(6)
            tool_seq = rm.group(7)
            lines.append(json.dumps({
                "schema": SCHEMA_VERSION,
                "type": "assistant_turn",
                "run_id": cur_run,
                "request_ordinal": ordinal,
                "count_only": True,
                "stop_reason": "stop" if tool_seq == "-" else "toolUse",
                "tool_seq": tool_seq,
                "usage": {
                    "input": uncached,
                    "cache_read": cache_read,
                    "cache_write": 0,
                    "output": output_incl,
                    "reasoning": reasoning,
                    "provider_usd": usd_str,
                    "cost_source": "provider_total",
                },
            }))
    return summarize_stream(lines, baseline_rates=baseline_rates)


def bench_streaming(fixture_path: Path, scale: int = 100) -> dict[str, Any]:
    """Compare streaming time and peak memory on small vs 100x synthetic inputs."""
    base_lines = [ln for ln in fixture_path.read_text(encoding="utf-8").splitlines() if ln.strip()]
    meta = json.loads(base_lines[0])
    scaled_lines = [json.dumps(meta)]
    ordinal = 0
    for rep in range(scale):
        ordinal += 1
        scaled_lines.append(json.dumps({
            "type": "assistant_turn",
            "request_ordinal": ordinal,
            "timestamp_ms": rep * 1000 + 100,
            "stop_reason": "toolUse",
            "usage": {"input": 100, "cache_read": 1000, "cache_write": 0, "output": 20, "reasoning": 5, "provider_usd": "0.0001", "cost_source": "provider_total"},
        }))
        cid = f"bench_{rep}"
        scaled_lines.append(json.dumps({
            "type": "tool_start", "call_id": cid, "tool_name": "search_code", "tool_category": "S",
            "timestamp_ms": rep * 1000 + 200, "raw_text": "X" * 1024,
        }))
        scaled_lines.append(json.dumps({
            "type": "tool_end", "call_id": cid, "tool_name": "search_code", "tool_category": "S",
            "timestamp_ms": rep * 1000 + 250, "verified": True, "raw_result": "Y" * 1024,
        }))
    ordinal += 1
    scaled_lines.append(json.dumps({
        "type": "assistant_turn",
        "request_ordinal": ordinal,
        "timestamp_ms": scale * 1000 + 500,
        "stop_reason": "stop",
        "usage": {"input": 100, "cache_read": 2000, "cache_write": 0, "output": 20, "reasoning": 5, "provider_usd": "0.0001", "cost_source": "provider_total"},
    }))

    def _measure(lines_iter: list[str]) -> dict[str, Any]:
        tracemalloc.start()
        t0 = time.perf_counter()
        res = summarize_stream(lines_iter)
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        _, peak = tracemalloc.get_traced_memory()
        tracemalloc.stop()
        return {"elapsed_ms": round(elapsed_ms, 3), "peak_bytes": peak, "requests": res["runs"][0]["requests"]}

    small_stats = _measure(base_lines)
    scaled_stats = _measure(scaled_lines)

    # Compare against existing summary-only path on the synthetic receipt.
    small_res = summarize_stream(base_lines)
    receipt = to_cost_receipt(small_res["runs"][0])
    tracemalloc.start()
    t0 = time.perf_counter()
    cost_summary = review_cost.summarize([receipt])
    cost_ms = (time.perf_counter() - t0) * 1000.0
    _, cost_peak = tracemalloc.get_traced_memory()
    tracemalloc.stop()
    return {
        "small_stream": small_stats,
        "scaled_100x_stream": scaled_stats,
        "summary_only_cost": {"elapsed_ms": round(cost_ms, 3), "peak_bytes": cost_peak, "usd": cost_summary["usd"]},
    }


def _parse_rates(spec: str | None) -> dict[str, str] | None:
    if not spec:
        return None
    out: dict[str, str] = {}
    for part in spec.split(","):
        if "=" not in part:
            raise ValueError(f"invalid rate specification: {part!r}")
        k, v = part.split("=", 1)
        key = k.strip()
        if key not in ("input_per_m", "cache_read_per_m", "cache_write_per_m", "output_per_m"):
            raise ValueError(f"unsupported rate key: {key!r}")
        out[key] = v.strip()
    return out


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input_path", nargs="?", type=Path, help="Path to JSONL turn/Pi events or #556 sanitized text")
    parser.add_argument("--from-pi", action="store_true", help="Convert Pi --mode json JSONL events on input_path")
    parser.add_argument("--import-556", action="store_true", help="Import sanitized #556 text counters (count-only)")
    parser.add_argument("--run-id", default="pi-run", help="Run identifier when converting Pi JSON events")
    parser.add_argument("--baseline-rates", help="Comma-separated input_per_m=...,cache_read_per_m=...,output_per_m=...")
    parser.add_argument("--out-receipts", type=Path, help="Write qualifiable review_cost.py receipts array JSON")
    parser.add_argument("--bench-streaming", action="store_true", help="Measure small vs 100x streaming latency and peak RAM")
    args = parser.parse_args(argv)

    if args.bench_streaming:
        fixture = args.input_path or (THIS_DIR / "review_turns_synthetic.jsonl")
        print(json.dumps(bench_streaming(fixture), indent=2))
        return 0

    if not args.input_path:
        parser.error("input_path is required unless --bench-streaming is set")

    rates = _parse_rates(args.baseline_rates)
    if args.import_556:
        result = import_556_text(args.input_path.read_text(encoding="utf-8"), baseline_rates=rates)
    elif args.from_pi:
        with args.input_path.open("r", encoding="utf-8") as fh:
            pi_events = (json.loads(ln) for ln in fh if ln.strip())
            converted = (json.dumps(rec) for rec in convert_pi_events(pi_events, run_id=args.run_id))
            result = summarize_stream(converted, baseline_rates=rates)
    else:
        with args.input_path.open("r", encoding="utf-8") as fh:
            result = summarize_stream(fh, baseline_rates=rates)

    if args.out_receipts:
        receipts = [to_cost_receipt(r) for r in result["runs"]]
        review_cost.index(receipts)
        args.out_receipts.write_text(json.dumps(receipts, indent=2) + "\n", encoding="utf-8")

    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
