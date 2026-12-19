import io
import json
import sys
import tracemalloc
import unittest
from decimal import Decimal
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import review_cost  # noqa: E402
import review_turns  # noqa: E402


SYNTHETIC_FIXTURE = Path(__file__).resolve().parent / "review_turns_synthetic.jsonl"

HISTORICAL_556_TEXT = """
490-base sha256:1e7e8659ee1365e8f4add937482a2be2ea2f650b99af7aaafed31e27405cb170
1 24316 0 186 63 0.002506 R
2 6265 24064 504 213 0.000900292 G
3 7420 30208 304 48 0.000954224 G
4 7311 37376 273 49 0.000952428 G
5 3399 44544 5048 4852 0.002492732 G
6 9282 47616 1679 1398 0.001742648 SS
7 4957 56832 197 25 0.000744996 G
8 4343 61440 309 28 0.00074222 SS
9 4815 65536 176 23 0.000748508 G
10 3183 70144 3513 3228 0.001933932 SS
11 6052 73216 154 15 0.000886448 F
12 947 78848 167 20 0.000398044 F
13 1295 79360 339 201 0.00050318 S
14 2497 80384 175 30 0.000560852 S
15 3653 82432 213 37 0.000697796 P
16 1103 86016 252 108 0.000469148 S
17 1761 87040 161 23 0.00050162 S
18 1685 88576 9779 9618 0.004345828 P
19 10352 90112 704 535 0.001587136 G
20 3397 100352 12888 12700 0.005795956 G
21 15852 103424 265 104 0.002001472 P
22 1299 118784 309 28 0.000609852 SS
23 3065 119808 185 20 0.000739924 G
24 2923 122368 5444 5299 0.002837004 S
25 7191 124928 155 12 0.001155884 S
26 1311 132096 142 18 0.000584188 G
27 1403 133120 2423 2263 0.00150886 G
28 4078 134144 3400 3271 0.002170232 G
29 5052 137728 4706 4568 0.002800784 S
30 7891 142336 218 54 0.001303308 G
31 2747 150016 866 544 0.001071148 PP
32 1779 152576 622 489 0.000884428 G
33 2261 154112 385 255 0.000842436 G
34 1626 156160 250 102 0.00073108 S
35 1359 157696 5606 5283 0.002851388 PP
36 6831 158720 287 126 0.00127406 G
37 2460 165376 2913 2780 0.001907328 G
38 3829 167424 3598 2898 0.002324372 -
490-candidate sha256:b175ca7ebc75b46189cc5ca53c7aefed6ec9537332c12ee9de670ef244a764d3
1 24376 0 157 12 0.0012659 R
2 2013 24320 1898 1610 0.00074301 GG
3 11467 26240 2282 1993 0.00133667 GG
4 9054 37632 2311 1885 0.001258896 GGG
5 6386 46592 1912 1789 0.001032676 S
6 4591 52864 4385 4232 0.001703642 G
7 6055 57344 5110 4849 0.002007782 SS
8 6138 63360 391 105 0.00061428 SS
9 937 69376 362 8 0.000363578 FFF
10 1146 70272 284 0 0.000353316 GG
11 2458 71296 1671 1360 0.000838088 SS
12 2725 73728 323 13 0.000454334 FFF
13 1192 76416 289 0 0.000375548 GG
14 2970 77568 849 589 0.000635904 FS
15 1625 80512 151 5 0.000368086 G
16 1820 82048 4990 4839 0.001834144 G
17 6906 83840 709 420 0.00080952 GG
18 4477 90624 565 314 0.000665222 FF
19 1296 94976 438 7 0.000481128 PPP
20 2100 96256 367 218 0.000503868 G
21 2828 98304 618 191 0.000621712 PPP
22 2054 101120 785 637 0.00064156 G
23 2533 103168 4338 3820 0.001737554 -
490-repeat2 sha256:f1a567f778b9eeb657df69e7febd66563e6a7bfca1a9ff82ac965bad66a7938d
1 24356 0 155 11 0.000954316 R
2 1863 24448 3052 2707 0.001837548 GG
3 8216 29312 374 45 0.000775896 GG
4 6167 37888 2255 1951 0.001728392 SG
5 3054 46208 403 85 0.000773524 SS
6 2086 49664 508 176 0.000825736 GS
7 6167 52224 1337 1072 0.001412752 GG
8 3285 59648 2978 2677 0.00220374 SG
9 3185 65664 2352 2030 0.0019473 SS
10 3233 71168 1029 709 0.001342568 SG
11 4114 75392 4044 3907 0.002924024 G
12 1034 83456 6836 6520 0.004289784 SS
13 3629 91264 687 369 0.001386784 SS
14 3890 95488 286 21 0.00123792 GG
15 3353 99584 4733 4415 0.003483048 SS
16 4491 107648 305 17 0.001390656 SG
17 2195 112384 146 9 0.00127586 G
18 605 114688 378 215 0.00135766 S
19 1572 115584 542 235 0.001483432 SG
20 1914 117632 491 325 0.001490724 S
21 1424 119936 174 13 0.001337624 S
22 769 121472 2947 2779 0.002715904 S
23 1155 125184 184 15 0.00138542 S
24 1734 126464 359 196 0.001506564 S
25 519 128512 1522 1385 0.002064804 G
26 1112 130432 2341 2211 0.002514852 G
27 607 133760 3524 3361 0.003121452 S
28 1040 137856 268 103 0.00155 S
29 1035 139136 312 152 0.00158462 S
30 1092 140416 4739 4423 0.003812972 SG
31 6811 145920 1273 1137 0.002340896 G
32 1447 153984 3159 2995 0.003171432 S
33 944 158464 912 586 0.002074624 SS
34 3035 160256 144 12 0.00178382 G
35 1664 163328 738 590 0.002062184 S
36 905 165632 1403 1235 0.0023904 S
37 1232 167936 1375 1214 0.002411212 S
38 1247 170496 1586 1303 0.002542852 SG
39 1845 173312 147 15 0.00187304 G
40 1528 175232 179 47 0.001896828 G
41 1348 176896 3619 3487 0.003626988 G
42 1624 181760 1697 1353 0.002724564 SS
43 772 184960 1487 1355 0.002620892 G
44 1142 187136 1911 1744 0.002867972 G
45 797 190080 809 72 0.002333992 -
490-repeat3 sha256:813d4116bedea00974df8558c16fd6181ac90c2e38545537debfd274a5a84158
1 24333 0 167 23 0.00224007 R
2 1980 24320 386 50 0.000308592 GG
3 633 26112 183 26 0.0001275372 G
4 335 26624 172 15 9.77244e-05 G
5 282 26880 177 20 9.4608e-05 G
6 234 27136 176 19 9.01416e-05 G
7 185 27392 214 57 9.72852e-05 G
8 430 27392 224 55 0.0001223352 G
9 1974 27648 550 58 0.0003592488 GGG
10 7086 29440 1036 704 0.000966204 GG
11 6440 36352 2588 2099 0.0013778112 GGG
12 7668 42752 2190 1855 0.0013727712 SS
13 5699 50432 250 8 0.0006181692 FF
14 849 56064 318 1 0.0002054484 GG
15 3109 57088 480 154 0.0004580628 GG
16 8205 60160 1303 967 0.001165446 GG
17 4805 68352 3876 3633 0.0016362612 FF
18 4588 72960 165 1 0.000506196 G
19 1943 77568 1758 1614 0.0007488108 S
20 2921 79360 8303 7976 0.002801406 GG
21 11334 82176 6298 5965 0.0029587656 SS
22 10312 93440 614 445 0.001168344 G
23 2378 103680 478 139 0.000419628 SS
24 4704 105984 284 115 0.0005721504 G
25 3465 110592 3094 2762 0.0013064052 SS
26 4491 113920 2221 1935 0.001138842 FS
27 3659 118272 167 1 0.0004503732 G
28 915 122112 865 699 0.0004151172 S
29 2190 122880 2368 2025 0.000981228 SS
30 4154 124928 185 16 0.0005043168 G
31 1522 129024 3923 3755 0.0013912944 G
32 6128 130560 36970 36642 0.011720856 SS
33 38030 136704 5487 5318 0.0051508224 G
34 6354 174592 3313 2892 0.0016705152 -
"""


class ReviewTurnsTest(unittest.TestCase):
    def test_interleaved_tool_spans_and_union_wall_time(self):
        # Red-first test: interleaved starts A (1300) and B (1350) and ends B (1450) and A (1500)
        # after one usage event, followed by a final generation without tools.
        with SYNTHETIC_FIXTURE.open("r", encoding="utf-8") as fh:
            summary = review_turns.summarize_stream(fh)
        self.assertEqual(summary["runs_count"], 1)
        run = summary["runs"][0]
        self.assertEqual(run["requests"], 2)
        self.assertEqual(run["billed_requests"], 2)
        self.assertEqual(run["tool_using_turns"], 1)
        self.assertEqual(run["final_turns"], 1)
        self.assertEqual(run["multi_tool_turns"], 1)
        self.assertEqual(run["single_tool_turns"], 0)
        self.assertEqual(run["rpc_calls"], 2)
        self.assertEqual(run["logical_calls"], 2)
        # Union of [1300, 1500] and [1350, 1450] is 200 ms, NOT 100 + 200 = 300 ms!
        self.assertEqual(run["elapsed_tool_union_ms"], 200)
        self.assertFalse(run["missing_timing"])
        self.assertEqual(run["other_output"], 140)  # (120-40) + (80-20)
        self.assertEqual(run["provider_usd"], "0.00020384")
        self.assertTrue(run["qualifiable"])
        # Reconcile directly to review_cost.py scorecard index/totals
        receipt = review_turns.to_cost_receipt(run)
        self.assertEqual(review_cost.summarize([receipt])["usd"], "0.00020384")

    def test_import_556_sanitized_counters_reproduction(self):
        imported = review_turns.import_556_text(HISTORICAL_556_TEXT)
        by_name = {r["run_id"]: r for r in imported["runs"]}
        self.assertEqual(by_name["490-base"]["requests"], 38)
        self.assertEqual(by_name["490-base"]["rpc_calls"], 43)
        self.assertEqual(by_name["490-base"]["cache_read"], 3814912)
        self.assertEqual(by_name["490-base"]["provider_usd"], "0.057061736")
        self.assertFalse(by_name["490-base"]["qualifiable"])
        self.assertTrue(by_name["490-base"]["count_only"])

        locals_runs = [by_name["490-candidate"], by_name["490-repeat2"], by_name["490-repeat3"]]
        self.assertEqual([r["requests"] for r in locals_runs], [23, 45, 34])
        self.assertEqual(sum(r["multi_tool_turns"] for r in locals_runs), 51)
        self.assertEqual(sum(r["cache_read"] for r in locals_runs), 9398656)
        self.assertEqual(sum(r["rpc_calls"] for r in locals_runs), 157)
        self.assertEqual(sum(r["tool_using_turns"] for r in locals_runs), 99)
        self.assertEqual(
            sum(r["counterfactual_alternate_requests"]["odd_intermediate_cache_read"] for r in locals_runs),
            4411008,
        )
        # Ensure count-only imports cannot be promoted to qualifiable review_cost receipts.
        with self.assertRaises(ValueError):
            review_turns.to_cost_receipt(by_name["490-base"])

    def test_pi_json_conversion_interleaving_nested_and_cost_separation(self):
        pi_events = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant",
                    "timestamp": 1797500000000,
                    "durationMs": 500,
                    "stopReason": "toolUse",
                    "provider": "openrouter",
                    "model": "deepseek/deepseek-v4.1-flash-1214",
                    "usage": {
                        "input": 500,
                        "output": 90,
                        "cacheRead": 0,
                        "cacheWrite": 0,
                        "reasoning": 30,
                        "cost": {"total": 0.0012},
                    },
                    "content": [
                        {"type": "toolCall", "id": "call_1", "name": "mcp__treedb__get_file_context", "arguments": {"max_bytes": 16384, "paths": [{"path": "a.go", "start_line": 1, "end_line": 10}, {"path": "b.go", "start_line": 20, "end_line": 30}]}},
                        {"type": "toolCall", "id": "call_2", "name": "mcp__treedb__code_graph", "arguments": {"symbol": "Foo"}},
                    ],
                },
            },
            {"type": "tool_execution_start", "toolCallId": "call_1", "toolName": "mcp__treedb__get_file_context", "timestamp": 1797500000600, "args": {"max_bytes": 16384, "paths": [{"path": "a.go", "start_line": 1, "end_line": 10}, {"path": "b.go", "start_line": 20, "end_line": 30}]}},
            {"type": "tool_execution_start", "toolCallId": "call_2", "toolName": "mcp__treedb__code_graph", "timestamp": 1797500000620, "args": {"symbol": "Foo"}},
            # Nested sub-call inside call_2
            {"type": "tool_execution_start", "toolCallId": "call_2/1", "parentToolCallId": "call_2", "toolName": "mcp__treedb__find_symbol", "timestamp": 1797500000640, "args": {"symbol": "Bar"}},
            {"type": "tool_execution_end", "toolCallId": "call_2/1", "parentToolCallId": "call_2", "toolName": "mcp__treedb__find_symbol", "timestamp": 1797500000700, "isError": False, "result": {"content": [{"type": "text", "text": "SECRET_RAW_TEXT_SHOULD_NOT_BE_RETAINED"}]}},
            {"type": "tool_execution_end", "toolCallId": "call_2", "toolName": "mcp__treedb__code_graph", "timestamp": 1797500000750, "isError": False, "result": {}},
            {"type": "tool_execution_end", "toolCallId": "call_1", "toolName": "mcp__treedb__get_file_context", "timestamp": 1797500000800, "isError": False, "result": {"details": {"spill": True, "bounded": True, "source_read": True, "visible_intervals": [{"path": "a.go", "ref": "head", "start_line": 1, "end_line": 10}, {"path": "b.go", "ref": "head", "start_line": 20, "end_line": 25}]}}},
            {
                "type": "message_end",
                "message": {
                    "role": "assistant",
                    "timestamp": 1797500001000,
                    "durationMs": 400,
                    "stopReason": "stop",
                    "usage": {
                        "input": 200,
                        "output": 50,
                        "cacheRead": 1000,
                        "cacheWrite": 0,
                        "reasoning": 10,
                        "provider_usd": "0.0005",
                        "cost_source": "provider_total",
                        "cost": {"total": 0.0009},
                    },
                    "content": [{"type": "text", "text": "RAW_FINAL_RESPONSE_SHOULD_NOT_BE_RETAINED"}],
                },
            },
        ]
        records = list(review_turns.convert_pi_events(pi_events, run_id="pi-conv"))
        serialized = "\n".join(json.dumps(r) for r in records)
        self.assertNotIn("SECRET_RAW_TEXT_SHOULD_NOT_BE_RETAINED", serialized)
        self.assertNotIn("RAW_FINAL_RESPONSE_SHOULD_NOT_BE_RETAINED", serialized)
        summary = review_turns.summarize_stream(io.StringIO(serialized))
        run = summary["runs"][0]
        self.assertEqual(run["requests"], 2)
        self.assertEqual(run["multi_tool_turns"], 1)
        self.assertEqual(run["nested_calls"], 1)
        self.assertEqual(run["spills"], 1)
        self.assertEqual(run["bounded_requests"], 1)
        self.assertEqual(run["elapsed_tool_union_ms"], 200)
        self.assertEqual(run["visible_coverage"]["unique_lines"], 16)
        # First turn had only Pi estimate, second had provider_usd -> overall run cannot qualify.
        self.assertFalse(run["qualifiable"])
        self.assertIn("missing_provider_charge", run["non_qualifiable_reasons"])
        self.assertEqual(run["pi_estimate_usd"], "0.0021")

    def test_validation_rejects_bad_runs_for_qualification(self):
        base_meta = {
            "schema": "treedb.review_turns.v1", "type": "run_meta", "run_id": "r1",
            "case": "c1", "repo": "org/repo", "head": "a"*40, "base": "b"*40,
            "diff_sha256": "c"*64, "provider": "openrouter", "model": "m",
            "effort": "low", "cache": "cold", "repeat": 1, "clean": True,
            "expected": [], "found": [], "false_positives": [],
            "evidence": "ev1", "server": "s1", "adapter": "a1", "skill": "k1",
            "review_verified": True,
        }
        cases = [
            ("zero_cache", [
                base_meta,
                {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "stop", "usage": {"input": 100, "cache_read": 0, "cache_write": 0, "output": 10, "reasoning": 2, "provider_usd": "0.001", "cost_source": "provider_total"}},
            ]),
            ("missing_charge", [
                base_meta,
                {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "stop", "usage": {"input": 100, "cache_read": 50, "cache_write": 0, "output": 10, "reasoning": 2}},
            ]),
            ("reasoning_gt_output", [
                base_meta,
                {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "stop", "usage": {"input": 100, "cache_read": 50, "cache_write": 0, "output": 5, "reasoning": 8, "provider_usd": "0.001", "cost_source": "provider_total"}},
            ]),
            ("interrupted_run", [
                base_meta,
                {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "error", "usage": {"input": 100, "cache_read": 50, "cache_write": 0, "output": 10, "reasoning": 2, "provider_usd": "0.001", "cost_source": "provider_total"}},
            ]),
            ("duplicate_call_id", [
                base_meta,
                {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "toolUse", "usage": {"input": 100, "cache_read": 50, "cache_write": 0, "output": 10, "reasoning": 2, "provider_usd": "0.001", "cost_source": "provider_total"}},
                {"type": "tool_start", "call_id": "dup", "tool_name": "search_code", "tool_category": "S", "timestamp_ms": 10},
                {"type": "tool_end", "call_id": "dup", "tool_name": "search_code", "tool_category": "S", "timestamp_ms": 20, "verified": True},
                {"type": "tool_start", "call_id": "dup", "tool_name": "search_code", "tool_category": "S", "timestamp_ms": 30},
                {"type": "tool_end", "call_id": "dup", "tool_name": "search_code", "tool_category": "S", "timestamp_ms": 40, "verified": True},
                {"type": "assistant_turn", "request_ordinal": 2, "stop_reason": "stop", "usage": {"input": 50, "cache_read": 100, "cache_write": 0, "output": 10, "reasoning": 2, "provider_usd": "0.001", "cost_source": "provider_total"}},
            ]),
        ]
        for label, events in cases:
            with self.subTest(label=label):
                payload = "\n".join(json.dumps(e) for e in events)
                run = review_turns.summarize_stream(io.StringIO(payload))["runs"][0]
                self.assertFalse(run["qualifiable"])
                # Diagnostics must still preserve spend even on failed/interrupted runs.
                if label != "missing_charge":
                    self.assertGreater(Decimal(run["provider_usd"]), Decimal("0"))

    def test_repeated_intervals_error_retries_and_rate_normalized_spend(self):
        events = [
            {"schema": "treedb.review_turns.v1", "type": "run_meta", "run_id": "r2", "case": "c2", "repo": "org/repo", "head": "a"*40, "base": "b"*40, "diff_sha256": "c"*64, "provider": "openrouter", "model": "m", "effort": "low", "cache": "cold", "repeat": 1, "clean": False, "expected": ["b1"], "found": ["b1"], "false_positives": [], "evidence": "ev2", "server": "s1", "adapter": "a1", "skill": "k1", "review_verified": True},
            {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "toolUse", "usage": {"input": 1000, "cache_read": 0, "cache_write": 0, "output": 20, "reasoning": 5, "provider_usd": "0.001", "cost_source": "provider_total"}},
            {"type": "tool_start", "call_id": "c1", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 100},
            {"type": "tool_end", "call_id": "c1", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 150, "is_error": True, "bounded": True, "verified": False},
            {"type": "tool_start", "call_id": "c2", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 160},
            {"type": "tool_end", "call_id": "c2", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 210, "is_error": False, "bounded": True, "verified": True, "source_read": True, "visible_intervals": [{"path": "x.go", "ref": "head", "start_line": 10, "end_line": 20}]},
            {"type": "assistant_turn", "request_ordinal": 2, "stop_reason": "toolUse", "usage": {"input": 500, "cache_read": 2000, "cache_write": 0, "output": 30, "reasoning": 10, "provider_usd": "0.001", "cost_source": "provider_total"}},
            {"type": "tool_start", "call_id": "c3", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 300},
            {"type": "tool_end", "call_id": "c3", "tool_name": "get_file_context", "tool_category": "G", "timestamp_ms": 340, "is_error": False, "bounded": True, "verified": True, "source_read": True, "visible_intervals": [{"path": "x.go", "ref": "head", "start_line": 15, "end_line": 25}]},
            {"type": "assistant_turn", "request_ordinal": 3, "stop_reason": "stop", "usage": {"input": 100, "cache_read": 3000, "cache_write": 0, "output": 40, "reasoning": 10, "provider_usd": "0.001", "cost_source": "provider_total"}},
        ]
        summary = review_turns.summarize_stream(
            io.StringIO("\n".join(json.dumps(e) for e in events)),
            baseline_rates={"input_per_m": "0.10", "cache_read_per_m": "0.003", "output_per_m": "0.40"},
        )
        run = summary["runs"][0]
        self.assertEqual(run["error_retries"], 1)
        self.assertEqual(run["repeated_intervals"], 1)
        self.assertEqual(run["visible_coverage"]["unique_lines"], 16)
        self.assertEqual(run["peak_prompt"], 3100)
        self.assertEqual(run["total_prompt"], 6600)
        self.assertIn("rate_normalized_usd", run)

    def test_streaming_bounded_memory_100x(self):
        base_lines = SYNTHETIC_FIXTURE.read_text(encoding="utf-8").splitlines()
        # Repeat 100x turns inside one streaming run while releasing pending tools per turn
        meta = json.loads(base_lines[0])
        stream_lines = [json.dumps(meta)]
        ordinal = 0
        for rep in range(100):
            ordinal += 1
            stream_lines.append(json.dumps({
                "type": "assistant_turn", "request_ordinal": ordinal, "timestamp_ms": rep * 1000 + 100,
                "stop_reason": "toolUse",
                "usage": {"input": 100, "cache_read": 1000, "cache_write": 0, "output": 20, "reasoning": 5, "provider_usd": "0.0001", "cost_source": "provider_total"},
            }))
            cid = f"c_{rep}"
            stream_lines.append(json.dumps({
                "type": "tool_start", "call_id": cid, "tool_name": "search_code", "tool_category": "S",
                "timestamp_ms": rep * 1000 + 200, "raw_text": "X" * 2048,
            }))
            stream_lines.append(json.dumps({
                "type": "tool_end", "call_id": cid, "tool_name": "search_code", "tool_category": "S",
                "timestamp_ms": rep * 1000 + 250, "verified": True, "raw_result": "Y" * 2048,
            }))
        ordinal += 1
        stream_lines.append(json.dumps({
            "type": "assistant_turn", "request_ordinal": ordinal, "timestamp_ms": 100500,
            "stop_reason": "stop",
            "usage": {"input": 100, "cache_read": 2000, "cache_write": 0, "output": 20, "reasoning": 5, "provider_usd": "0.0001", "cost_source": "provider_total"},
        }))
        tracemalloc.start()
        summary = review_turns.summarize_stream(io.StringIO("\n".join(stream_lines)))
        _, peak = tracemalloc.get_traced_memory()
        tracemalloc.stop()
        self.assertEqual(summary["runs"][0]["requests"], 101)
        self.assertEqual(summary["runs"][0]["max_pending_tools"], 1)
        # 100x stream with 2KB raw text per tool event (~400KB raw text) should not retain raw payloads.
        self.assertLess(peak, 4 * 1024 * 1024)
        self.assertNotIn("raw_text", json.dumps(summary))
        self.assertNotIn("raw_result", json.dumps(summary))

    def test_pi_conversion_preserves_missing_usage_and_top_level_verification_scope(self):
        # Missing counters in Pi usage must NOT be defaulted to 0.
        incomplete_pi = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant",
                    "stopReason": "stop",
                    "usage": {
                        "cacheRead": 100,
                        "output": 20,
                        "provider_usd": "0.001",
                        "cost_source": "provider_total",
                    },
                },
            }
        ]
        recs = list(review_turns.convert_pi_events(incomplete_pi, run_id="missing-counters"))
        res = review_turns.summarize_stream(io.StringIO("\n".join(json.dumps(r) for r in recs)))
        run = res["runs"][0]
        self.assertFalse(run["qualifiable"])
        self.assertIn("negative_or_missing_token_counts", run["non_qualifiable_reasons"])

        # Verified nested calls must not inflate top-level verified_calls past rpc_calls.
        base_lines = SYNTHETIC_FIXTURE.read_text(encoding="utf-8").splitlines()
        nested_lines = base_lines[:4] + [
            json.dumps({"type": "tool_start", "call_id": "call_b/1", "parent_call_id": "call_b", "tool_name": "find_symbol", "tool_category": "F", "timestamp_ms": 1360}),
            json.dumps({"type": "tool_end", "call_id": "call_b/1", "parent_call_id": "call_b", "tool_name": "find_symbol", "tool_category": "F", "timestamp_ms": 1400, "is_error": False, "verified": True}),
        ] + base_lines[4:]
        nested_run = review_turns.summarize_stream(io.StringIO("\n".join(nested_lines)))["runs"][0]
        self.assertEqual(nested_run["rpc_calls"], 2)
        self.assertEqual(nested_run["verified_calls"], 2)
        self.assertEqual(nested_run["nested_calls"], 1)
        self.assertEqual(nested_run["nested_verified_calls"], 1)
        receipt = review_turns.to_cost_receipt(nested_run)
        self.assertEqual(review_cost.summarize([receipt])["calls"], 2)

        # Cache-write pricing & omission labeling in rate_normalized_usd.
        cw_events = [
            {"type": "assistant_turn", "request_ordinal": 1, "stop_reason": "stop", "usage": {"input": 1000, "cache_read": 2000, "cache_write": 500, "output": 100, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"}},
        ]
        cw_jsonl = "\n".join(json.dumps(e) for e in cw_events)
        r_no_cw = review_turns.summarize_stream(
            io.StringIO(cw_jsonl),
            baseline_rates={"input_per_m": "1.0", "cache_read_per_m": "0.1", "output_per_m": "2.0"},
        )["runs"][0]
        self.assertEqual(r_no_cw["rate_normalized_excluded_cache_write_tokens"], 500)
        r_with_cw = review_turns.summarize_stream(
            io.StringIO(cw_jsonl),
            baseline_rates={"input_per_m": "1.0", "cache_read_per_m": "0.1", "cache_write_per_m": "0.5", "output_per_m": "2.0"},
        )["runs"][0]
        self.assertNotIn("rate_normalized_excluded_cache_write_tokens", r_with_cw)
        self.assertGreater(Decimal(r_with_cw["rate_normalized_usd"]), Decimal(r_no_cw["rate_normalized_usd"]))

        # Batch width inference for find_symbol (names/paths) and code_graph (symbols).
        batch_pi = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "toolUse",
                    "usage": {"input": 100, "cacheRead": 50, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
            {"type": "tool_execution_start", "toolCallId": "fs1", "toolName": "mcp__treedb__find_symbol", "timestamp": 100, "args": {"names": ["A", "B", "C"]}},
            {"type": "tool_execution_end", "toolCallId": "fs1", "toolName": "mcp__treedb__find_symbol", "timestamp": 120, "isError": False, "result": {"details": {"verified": True}}},
            {"type": "tool_execution_start", "toolCallId": "cg1", "toolName": "mcp__treedb__code_graph", "timestamp": 130, "args": {"symbols": ["X", "Y"]}},
            {"type": "tool_execution_end", "toolCallId": "cg1", "toolName": "mcp__treedb__code_graph", "timestamp": 150, "isError": False, "result": {"details": {"verified": True}}},
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "stop",
                    "usage": {"input": 100, "cacheRead": 100, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
        ]
        batch_recs = list(review_turns.convert_pi_events(batch_pi, run_id="batch-width"))
        batch_run = review_turns.summarize_stream(io.StringIO("\n".join(json.dumps(r) for r in batch_recs)))["runs"][0]
        self.assertEqual(batch_run["rpc_calls"], 2)
        self.assertEqual(batch_run["logical_calls"], 5)

        # Unverified top-level call must disqualify the run before to_cost_receipt().
        unver_lines = [
            ln.replace('"call_id":"call_b","parent_call_id":null,"tool_name":"mcp__treedb__search_code","tool_category":"S","timestamp_ms":1450,"is_error":false,"spill":false,"bounded":true,"logical_calls":1,"rpc_calls":1,"verified":true',
                       '"call_id":"call_b","parent_call_id":null,"tool_name":"mcp__treedb__search_code","tool_category":"S","timestamp_ms":1450,"is_error":false,"spill":false,"bounded":true,"logical_calls":1,"rpc_calls":1,"verified":false')
            for ln in SYNTHETIC_FIXTURE.read_text(encoding="utf-8").splitlines()
        ]
        unver_run = review_turns.summarize_stream(io.StringIO("\n".join(unver_lines)))["runs"][0]
        self.assertFalse(unver_run["qualifiable"])
        self.assertIn("unverified_top_level_calls", unver_run["non_qualifiable_reasons"])
        with self.assertRaises(ValueError):
            review_turns.to_cost_receipt(unver_run)

    def test_pi_camel_case_total_from_provider(self) -> None:
        pi_events = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant",
                    "stopReason": "stop",
                    "usage": {
                        "input": 1000,
                        "cacheRead": 500,
                        "cacheWrite": 0,
                        "output": 120,
                        "reasoning": 40,
                        "cost": {
                            "input": 0.005,
                            "output": 0.002,
                            "total": 0.0006946,
                            "totalFromProvider": True,
                        },
                    },
                },
            }
        ]
        recs = list(review_turns.convert_pi_events(pi_events, run_id="pi-provider"))
        run = review_turns.summarize_stream(io.StringIO("\n".join(json.dumps(r) for r in recs)))["runs"][0]
        self.assertEqual(run["billed_requests"], 1)
        self.assertEqual(run["provider_usd"], "0.0006946")
        self.assertEqual(run["cost_sources"], ["provider_total"])
        self.assertEqual(run["small_single_read_turns"], 0)

        # Single-span get_file_context turn increments small_single_read_turns.
        nibble = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "toolUse",
                    "usage": {"input": 100, "cacheRead": 50, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
            {"type": "tool_execution_start", "toolCallId": "g1", "toolName": "mcp__treedb__get_file_context", "timestamp": 100, "args": {"path": "a.go", "start_line": 1, "end_line": 20}},
            {"type": "tool_execution_end", "toolCallId": "g1", "toolName": "mcp__treedb__get_file_context", "timestamp": 120, "isError": False, "result": {"details": {"verified": True}}},
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "stop",
                    "usage": {"input": 100, "cacheRead": 100, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
        ]
        nibble_recs = list(review_turns.convert_pi_events(nibble, run_id="nibble"))
        nibble_run = review_turns.summarize_stream(io.StringIO("\n".join(json.dumps(r) for r in nibble_recs)))["runs"][0]
        self.assertEqual(nibble_run["small_single_read_turns"], 1)

        # Full-function 120-line single read must NOT count as a small nibbling read.
        full_fn = [
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "toolUse",
                    "usage": {"input": 100, "cacheRead": 50, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
            {"type": "tool_execution_start", "toolCallId": "g2", "toolName": "mcp__treedb__get_file_context", "timestamp": 100, "args": {"path": "a.go", "start_line": 1, "end_line": 120}},
            {"type": "tool_execution_end", "toolCallId": "g2", "toolName": "mcp__treedb__get_file_context", "timestamp": 120, "isError": False, "result": {"details": {"verified": True}}},
            {
                "type": "message_end",
                "message": {
                    "role": "assistant", "stopReason": "stop",
                    "usage": {"input": 100, "cacheRead": 100, "cacheWrite": 0, "output": 20, "reasoning": 0, "provider_usd": "0.001", "cost_source": "provider_total"},
                },
            },
        ]
        full_recs = list(review_turns.convert_pi_events(full_fn, run_id="full-fn"))
        full_run = review_turns.summarize_stream(io.StringIO("\n".join(json.dumps(r) for r in full_recs)))["runs"][0]
        self.assertEqual(full_run["small_single_read_turns"], 0)


if __name__ == "__main__":
    unittest.main()
