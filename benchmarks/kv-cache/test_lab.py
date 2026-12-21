import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import lab


class LabTests(unittest.TestCase):
    def test_baselines(self):
        rr = lab.Targets("baseline")
        self.assertEqual([rr.pick(i) for i in (0, 0, 1, 2)], ["gpu-a", "gpu-b"] * 2)
        sticky = lab.Targets("sticky")
        self.assertEqual([sticky.pick(i) for i in (0, 1, 1, 0)],
                         ["gpu-a", "gpu-b", "gpu-b", "gpu-a"])
        for name in ("affinity", "prefix", "events"):
            self.assertIsNone(lab.Targets(name).pick(0))

    def test_workload(self):
        first, second = lab.synthetic(2, 3)
        self.assertEqual(len(first), 3)
        self.assertEqual(first[0]["messages"], first[1]["messages"][:-2])
        self.assertEqual(first[0]["messages"][0], second[0]["messages"][0])
        self.assertNotEqual(first[0]["messages"][1], second[0]["messages"][1])

    def test_isolation_requires_both_replicas(self):
        env = {"KV_KEY_A": "a", "KV_KEY_B": "b"}
        for second in ([0, 4, 0, 4], [0, 4, 1, 4], [0, None, 0, 4], [0, 4, 0, 0]):
            replies = [dict(backend=target, cached_prompt_tokens=n)
                       for target, counts in zip(lab.REPLICAS, ([0, 4, 0, 4], second))
                       for n in counts]
            with patch.object(lab.kv, "send", side_effect=replies):
                if second == [0, 4, 0, 4]:
                    self.assertEqual(lab.verify("local", env)["gpu-b"], second)
                else:
                    with self.assertRaisesRegex(RuntimeError, "gpu-b"):
                        lab.verify("local", env)

    def test_report_separates_client_and_partial_server_timings(self):
        row = dict(workers=2, mode="affinity", requests=2, reported=2,
                   token_hit_ratio=.5, uncached_tokens=10, p50_ms=40, p95_ms=50,
                   rps=10, verdict="pass", server=dict(timed=2, p50_ms=7))
        partial = dict(row, server=dict(timed=1, p50_ms=1))
        with tempfile.TemporaryDirectory() as tmp:
            lab.report(Path(tmp), dict(kind="GPU", status="complete", trials=[row, partial]))
            rows = (Path(tmp) / "report.md").read_text().splitlines()
        self.assertIn("| 40 | 50 | 7 |", rows[-2])
        self.assertIn("| 40 | 50 | partial |", rows[-1])

    def test_gates(self):
        base = dict(requests=100, timed=100, reported=100, p50_ms=100, p95_ms=200, rps=10)
        self.assertTrue(all(lab.gates(base, dict(base, p50_ms=80)).values()))
        for key, value in (("reported", 94), ("timed", 98), ("p95_ms", 201),
                           ("rps", 9), ("p50_ms", 81)):
            trial = dict(base, p50_ms=80)
            trial[key] = value
            self.assertFalse(all(lab.gates(base, trial).values()), key)


if __name__ == "__main__":
    unittest.main()
