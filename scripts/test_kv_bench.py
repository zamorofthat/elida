import unittest
from unittest.mock import patch
from types import SimpleNamespace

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

    @patch.dict("os.environ", KV_KEY_A="one", KV_KEY_B="two")
    def test_isolate_requires_same_confirmed_replica(self):
        args = SimpleNamespace(backend=["a"], url="mock", model="mock")
        for names, expected in [(["a"] * 4, 0), (["a", "a", "b", "b"], 1), ([None] * 4, 1)]:
            rows = [dict(backend=name, cached_prompt_tokens=count)
                    for name, count in zip(names, [0, 100, 0, 100])]
            with patch.object(kv, "send", side_effect=rows):
                self.assertEqual(kv.isolate(args), expected)

    def test_isolation(self):
        self.assertEqual(kv.verdict([0, 500, 0, 500]), "pass")
        self.assertEqual(kv.verdict([0, 500, 2, 500]), "fail")
        self.assertEqual(kv.verdict([0, 0, 0, 0]), "inconclusive")
        self.assertEqual(kv.verdict([None, 500, None, 500]), "inconclusive")


if __name__ == "__main__":
    unittest.main()
