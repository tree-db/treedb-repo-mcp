import copy
import unittest

from review_cost import compare, summarize


class CostTest(unittest.TestCase):
    def setUp(self):
        row = dict(case="bug", repo="org/repo", head="a"*40, base="b"*40,
                   diff_sha256="c"*64, provider="router", model="m", effort="max",
                   cache="cold", repeat=1, clean=False, expected=["bug-1"],
                   found=["bug-1"], false_positives=[], evidence="checked/b",
                   review_verified=True, calls=4, verified=4, source_reads=2,
                   overflows=1, requests=3, billed_requests=3, usage_requests=3, usd="0.10",
                   input=50, cache_read=100, cache_write=0, reasoning=5,
                   other_output=2, server="a", adapter="b", skill="v1")
        self.old = [row, dict(row, case="clean", head="e"*40, diff_sha256="d"*64,
                              clean=True, expected=[], found=[], evidence="checked/c")]
        self.new = copy.deepcopy(self.old)
        for r in self.new:
            r.update(usd="0.06", evidence="candidate/"+r["case"], overflows=0, cache_read=60)

    def test_matched(self):
        got = compare(self.old, self.new[::-1])
        self.assertEqual(got["verdict"], "pass")
        self.assertEqual(got["savings_pct"], 40)
        self.assertEqual(got["candidate"]["cache_read"], 120)

    def test_incomplete(self):
        for change in [dict(head="f"*40), dict(effort="high"), dict(cache="warm"),
                       dict(usd=None), dict(usd="NaN"), dict(usd="-1"), dict(verified=3),
                       dict(source_reads=0), dict(review_verified=False), dict(expected=[]),
                       dict(billed_requests=2), dict(model="missing"), dict(cache_read=-1),
                       dict(input=True), dict(evidence=""), dict(diff_sha256="f"*64)]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                compare(self.old, [dict(self.new[0], **change), self.new[1]])
        with self.assertRaises(ValueError):
            compare(self.old, self.new[:1])
        with self.assertRaises(ValueError):
            summarize(self.old*2)
        with self.assertRaises(ValueError):
            compare(self.old, self.old)

    def test_incomplete_token_usage(self):
        for change in [dict(input=0, cache_read=0), dict(reasoning=0, other_output=0),
                       dict(other_output=0), dict(usage_requests=2),
                       dict(input=0, cache_read=0, reasoning=0, other_output=0)]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                compare(self.old, [dict(self.new[0], **change), self.new[1]])
            with self.subTest(change=change), self.assertRaises(ValueError):
                summarize([dict(self.old[0], **change)])
        # Real all-cache-hit prompts and non-reasoning output remain valid.
        summarize([dict(self.old[0], input=0, reasoning=0, other_output=3)])

    def test_no_false_savings(self):
        for idx, change in [(0,dict(found=[])),(1,dict(false_positives=["new"])),(0,dict(usd="0.13"))]:
            rows=copy.deepcopy(self.new)
            rows[idx].update(change)
            self.assertEqual(compare(self.old, rows)["verdict"], "fail")
        self.assertEqual(compare(self.old[:1], self.new[:1])["verdict"], "inconclusive")

    def test_separate_efforts_and_controls(self):
        other = dict(self.old[0],effort="high",evidence="old-high",found=[])
        new_other = dict(other, evidence="new-high",usd="0.05")
        self.assertEqual(compare(self.old+[other], self.new+[new_other])["verdict"], "inconclusive")

    def test_cache_decomposition(self):
        for row in self.new:
            row.update(requests=2, billed_requests=2, usage_requests=2, cache_read=50)
        got = compare(self.old, self.new)
        self.assertEqual(got["cache"]["saved"], 100)
        self.assertAlmostEqual(got["cache"]["from_request_count"], 200/3, places=3)
        self.assertAlmostEqual(got["cache"]["from_mean_size"], 100/3, places=3)
        self.assertEqual(got["cells"][0]["cache"]["candidate_per_request"], 25)
        self.assertEqual(got["cache"]["savings_pct"], 50)

    def test_no_cache_savings_or_cost_shift(self):
        for changes in [dict(cache_read=100), dict(input=300), dict(usd="0.09")]:
            rows = [dict(row, **changes) for row in self.new]
            self.assertEqual(compare(self.old, rows)["verdict"], "fail")
        old = [dict(r, cache_read=0) for r in self.old]
        self.assertEqual(compare(old, self.new)["verdict"], "inconclusive")

    def test_preexisting_miss(self):
        for arm in [self.old, self.new]:
            arm[0]["expected"].append("also-missed")
        got = compare(self.old, self.new)
        self.assertEqual(got["verdict"], "pass")
        self.assertEqual(got["undetected"][0][1], "also-missed")
        self.old[0]["found"].clear()
        self.assertEqual(compare(self.old, self.new)["verdict"], "inconclusive")

    def test_repeat_without_cache_is_inconclusive(self):
        def repeat(rows):
            return rows + [dict(r, repeat=2, cache_read=0, evidence=r["evidence"]+"-2") for r in rows]

        got = compare(repeat(self.old), repeat(self.new))
        self.assertEqual(got["verdict"], "inconclusive")
        self.assertEqual(got["missing_cache"][0][-1], 2)

    def test_later_detection_does_not_hide_miss(self):
        for rows in [self.old, self.new]:
            rows[0]["expected"].append("bug-2")
            rows.extend([dict(row, repeat=2, evidence=row["evidence"]+"-2",
                              found=list(row["expected"])) for row in rows])
        got = compare(self.old, self.new[::-1])
        self.assertEqual(got["verdict"], "pass")
        self.assertEqual(got["undetected"], [(got["cells"][0]["cell"], "bug-2")])
        self.assertEqual(got["undetected"][0][0][-1], 1)
