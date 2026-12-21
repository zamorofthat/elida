import unittest

import compare_revisions as c


def synthetic(stage="primary", rate=None):
    return [dict(r, binary_sha256=r["build"], workload_sha256="same", requests=640,
                 late=0 if rate else None, p50_ms=100 if r["profile"] == "baseline"
                 else (90 if r["build"] == "A" else 80)) for r in c.matrix(stage, rate)]


class Comparisons(unittest.TestCase):
    def test_order_and_direction(self):
        rows = synthetic()
        self.assertEqual(len(rows), 16)
        self.assertEqual([r["build"] for r in rows[::2]], list("ABBABAAB"))
        self.assertEqual([r["profile"] for r in rows[4:6]], ["prefix", "baseline"])
        self.assertEqual(len(synthetic("preflight", 160)), 8)
        self.assertEqual(len(synthetic("fixed", 160)), 32)
        result = c.compare(rows)["native"]
        self.assertAlmostEqual(result["median"]["p50_ms"]["B-A"], -10)
        self.assertEqual(c.compare(rows[:-1])["native"]["status"], "incomplete")
        rows[0]["p50_ms"] = 0
        self.assertIsNone(c.compare(rows)["native"]["median"]["p50_ms"])

    def test_invalid_pairs(self):
        for change in [dict(driver="aiperf"), dict(workload_sha256="other"),
                       dict(binary_sha256="other"), dict(requests=639)]:
            rows = synthetic()
            rows[0].update(change)
            with self.assertRaises(ValueError):
                c.compare(rows)
        rows = synthetic()
        with self.assertRaises(ValueError):
            c.compare(rows + rows[:1])
        rows = synthetic("fixed", 160)
        rows[0]["late"] = 1
        result = c.compare(rows)
        self.assertEqual(result["native"]["valid"], 3)
        self.assertEqual(result["native"]["status"], "incomplete")
        self.assertEqual(result["aiperf"]["valid"], 4)
        self.assertFalse(result["native"]["median"])

    def test_pooled_gaps_and_context(self):
        rows = [dict(session=0, turn=i, reason="load" if i == 0 else "spill",
                     replica=g, start_us=t, dispatch_us=i, upstream_us=10, prompt_tokens=12,
                     cached_prompt_tokens=1)
                for i, (g, t) in enumerate([("a", 100), ("b", 110), ("a", 140)])]
        stats = c.trace_stats(dict(requests=rows, iterations=[{"context": 1}, {"context": 3}]))
        self.assertEqual(stats["gap_us"], 42)
        self.assertEqual(stats["context_mean"], 2.5)
        self.assertEqual(stats["switches"], 2)
        self.assertEqual(stats["spills"], 2)
        self.assertEqual(stats["prompt_tokens"], 36)
