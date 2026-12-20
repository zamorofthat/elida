import unittest

import kv_bench as kv


class TestKV(unittest.TestCase):
    def test_mixed(self):
        stats = kv.summarize([
            {"route_reason": "session", "ttft_ms": 10, "prompt_tokens": 10, "cached_prompt_tokens": 5},
            {"route_reason": "prefix", "ttft_ms": 20, "prompt_tokens": 20, "cached_prompt_tokens": 0},
            {"route_reason": "session", "ttft_ms": 30, "prompt_tokens": 999},
        ])
        self.assertEqual(stats["reported"], 2)
        self.assertEqual(stats["token_hit_ratio"], 5 / 30)
        self.assertEqual(stats["affinity_accuracy"], .5)
        self.assertEqual(stats["uncached_tokens"], 25)
        self.assertEqual(stats["p95_ms"], 30)
        self.assertIsNone(kv.summarize([])["uncached_tokens"])

    def test_isolation(self):
        self.assertEqual(kv.verdict([0, 500, 0, 500]), "pass")
        self.assertEqual(kv.verdict([0, 500, 2, 500]), "fail")
        self.assertEqual(kv.verdict([0, 0, 0, 0]), "inconclusive")
        self.assertEqual(kv.verdict([None, 500, None, 500]), "inconclusive")


if __name__ == "__main__":
    unittest.main()
