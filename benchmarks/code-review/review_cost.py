"""Offline comparison of sanitized, manually adjudicated Pi review receipts."""

import argparse
import json
import re
from decimal import Decimal, InvalidOperation
from pathlib import Path

CELL = ("repo", "case", "head", "base", "diff_sha256", "provider", "model", "effort", "cache", "repeat")
COUNTS = ("calls", "verified", "source_reads", "overflows", "requests", "billed_requests", "usage_requests",
          "input", "cache_read", "cache_write", "reasoning", "other_output")


def charge(row):
    try:
        value = Decimal(str(row.get("usd")))
    except InvalidOperation as exc:
        raise ValueError("missing or invalid provider charge") from exc
    if not value.is_finite() or value <= 0:
        raise ValueError("expected positive provider charge")
    return value


def index(rows):
    if not isinstance(rows, list) or not rows:
        raise ValueError("expected a nonempty array of run receipts")
    indexed = {}
    receipts = set()
    cases = {}
    for i, row in enumerate(rows):
        if not isinstance(row, dict):
            raise ValueError(f"invalid receipt {i}")
        for k in CELL[:-1] + ("server", "adapter", "skill", "evidence"):
            if not isinstance(row.get(k), str) or not row[k].strip():
                raise ValueError(f"receipt {i} missing {k}")
        for k in COUNTS + ("repeat",):
            if type(row.get(k)) is not int or row[k] < 0:
                raise ValueError(f"invalid {k} in receipt {i}")
        if (not all(re.fullmatch(r"[a-f0-9]{40}(?:[a-f0-9]{24})?", row[k]) for k in ("head", "base"))
                or not re.fullmatch(r"[a-f0-9]{64}", row["diff_sha256"])):
            raise ValueError(f"receipt {i} requires full commit and diff hashes")
        if (row.get("review_verified") is not True or row["verified"] != row["calls"]
                or not 0 < row["source_reads"] < row["calls"] or row["overflows"] > row["calls"]):
            raise ValueError(f"receipt {i} lacks verified review and source evidence")
        charge(row)
        if row["requests"] == 0 or row["requests"] != row["billed_requests"]:
            raise ValueError(f"incomplete provider receipts for run {i}")
        if (row["usage_requests"] != row["requests"] or prompt_tokens(row) < row["requests"]
                or row["reasoning"] + row["other_output"] < row["requests"] or not row["other_output"]):
            raise ValueError(f"incomplete provider token usage for run {i}")
        for k in ("found", "false_positives", "expected"):
            ids = row.get(k)
            if (not isinstance(ids, list) or not all(isinstance(x, str) and x.strip() for x in ids)
                    or len(set(ids)) != len(ids)):
                raise ValueError(f"invalid defect IDs for {k} in receipt {i}")
        if (row.get("clean") is not (not row["expected"])
                or not set(row["found"]).issubset(row["expected"])
                or set(row["false_positives"]).intersection(row["expected"])):
            raise ValueError(f"invalid adjudication for receipt {i}")
        key = tuple(row[k] for k in CELL)
        if key in indexed or row["evidence"] in receipts:
            raise ValueError("duplicate cell or receipt")
        truth = set(row["expected"])
        case = (row["repo"], row["head"], row["base"], row["diff_sha256"])
        if cases.setdefault(case, truth) != truth:
            raise ValueError("inconsistent adjudication across runs")
        receipts.add(row["evidence"])
        indexed[key] = row
    return indexed


def totals(rows):
    return dict({k: sum(r[k] for r in rows) for k in COUNTS},
                runs=len(rows), usd=str(sum(charge(r) for r in rows)),
                confirmed=sum(len(r["found"]) for r in rows),
                false_positives=sum(len(r["false_positives"]) for r in rows))


def summarize(rows):
    index(rows)
    return totals(rows)


def cache_delta(a, b):
    # Change the request count first, holding the baseline mean constant.
    old_mean = a["cache_read"] / a["requests"]
    new_mean = b["cache_read"] / b["requests"]
    saved = a["cache_read"] - b["cache_read"]
    return dict(saved=saved, baseline_per_request=round(old_mean, 4),
                candidate_per_request=round(new_mean, 4),
                savings_pct=round(100 * saved / a["cache_read"], 4) if a["cache_read"] else None,
                from_request_count=round((a["requests"] - b["requests"]) * old_mean, 4),
                from_mean_size=round(b["requests"] * (old_mean - new_mean), 4))


def prompt_tokens(row):
    return row["input"] + row["cache_read"] + row["cache_write"]


def compare(baseline, candidate):
    old, new = index(baseline), index(candidate)
    if old.keys() != new.keys():
        raise ValueError("unequal or mismatched replay cells")
    if {r["evidence"] for r in baseline}.intersection(r["evidence"] for r in candidate):
        raise ValueError("cannot reuse receipts between arms")
    cells, failures, missing = [], [], []
    controls, baseline_cache = {}, {}
    undetected = []
    for key, a in old.items():
        b = new[key]
        if set(a["expected"]) != set(b["expected"]):
            raise ValueError("changed adjudication between arms")
        group = tuple(a[k] for k in ("provider", "model", "effort", "cache", "repeat"))
        baseline_cache[group] = baseline_cache.get(group, 0) + a["cache_read"]
        flags = controls.setdefault(group, set())
        if a["clean"] or a["found"]:
            flags.add(a["clean"])
        undetected.extend((key, defect) for defect in set(b["expected"]) - set(b["found"]))
        lost = sorted(set(a["found"]) - set(b["found"]))
        added = sorted(set(b["false_positives"]) - set(a["false_positives"]))
        if lost or added:
            failures.append(dict(cell=key, lost=lost, new_false_positives=added))
        cells.append(dict(cell=key, baseline=a["evidence"], candidate=b["evidence"],
                          baseline_usd=str(charge(a)), candidate_usd=str(charge(b)),
                          cache=cache_delta(a, b), delta={k: b[k]-a[k] for k in COUNTS}))
    for group, flags in controls.items():
        if len(flags) != 2:
            missing.append(group)
    before, after = totals(baseline), totals(candidate)
    savings = 100 * (1 - Decimal(after["usd"]) / Decimal(before["usd"]))
    verdict = "pass"
    missing_cache = [group for group, tokens in baseline_cache.items() if not tokens]
    if missing or missing_cache:
        verdict = "inconclusive"
    elif (savings < 25 or after["cache_read"] >= before["cache_read"]
          or prompt_tokens(after) >= prompt_tokens(before)):
        verdict = "fail"
    if failures:
        verdict = "fail"
    return dict(verdict=verdict, baseline=before, candidate=after,
                savings_pct=round(float(savings), 4), cells=cells,
                cache=cache_delta(before, after), regressions=failures, missing_pairs=missing,
                missing_cache=missing_cache, undetected=sorted(undetected))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path, nargs="?")
    args = parser.parse_args()
    try:
        baseline = json.loads(args.baseline.read_text(encoding="utf-8"))
        if args.candidate:
            result = compare(baseline, json.loads(args.candidate.read_text(encoding="utf-8")))
        else:
            result = dict(verdict="baseline_only", baseline=summarize(baseline))
    except (ValueError, OSError) as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2))
    return 0 if result["verdict"] in ("pass", "baseline_only") else 1


if __name__ == "__main__":
    raise SystemExit(main())
