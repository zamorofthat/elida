import itertools
import unittest

import pacing as p


def row(order=1):
    return dict(replica="gpu-a", pace_entry_us=10, pace_target_us=5010,
                pace_release_us=5011, pace_wait_ns=5001000, pace_order=order, dispatch_us=5020)


class PacingTests(unittest.TestCase):
    def test_order(self):
        order = p.matrix()
        self.assertEqual(len(order), 21)
        self.assertEqual({tuple(t["profile"] for t in order[i:i+3]) for i in range(0,18,3)},
                         set(itertools.permutations(["baseline","prefix","paced"])))
        self.assertTrue(all(t["fixed"] == (i >= 18) for i,t in enumerate(order)))

    def test_timer_overshoot_is_visible(self):
        stats = p.pacing_stats([row(), dict(row(), replica="gpu-b"), row(2)], True)
        self.assertEqual(stats["overshoots"], 3)
        self.assertEqual(stats["max_wait_ms"], 5.001)
        self.assertEqual(stats["cap_hits"], 3)

    def test_reject_malformed_traces(self):
        for rows in ([row(),row()], [row(2)], [dict(row(), pace_target_us=5011)],
                     [dict(row(), pace_release_us=5009)], [dict(row(), dispatch_us=5000)],
                     [dict(row(), pace_wait_ns=0)], [{}]):
            with self.assertRaises(ValueError):
                p.pacing_stats(rows, True)
        with self.assertRaises(ValueError):
            p.pacing_stats([row()], False)

    def test_changes_count_wait_and_exclude_late(self):
        control = dict(p50_ms=10, p95_ms=25, rps=200, uncached_tokens=100, late=None)
        paced = dict(control, p50_ms=12, mean_wait_ms=3)
        self.assertAlmostEqual(p.change(paced,control)["p50_ms"],20)
        self.assertIsNone(p.change(dict(paced,late=1),dict(control,late=0)))
        self.assertIsNone(p.change(paced,dict(control,late=0)))

    def test_bursts_exclude_first_turns_and_completed_calls(self):
        rows = [dict(start_us=t, dispatch_us=10, end_us=10000, turn=0, replica="gpu-a")
                for t in (0, 1000, 2000)]
        rows.append(dict(rows[-1], turn=1, start_us=4999))
        self.assertEqual(p.burst_count(rows[::-1]), 1)
        for change in [dict(start_us=5000), dict(replica="gpu-b"), dict(turn=0)]:
            self.assertEqual(p.burst_count(rows[:3]+[dict(rows[3], **change)]), 0)
        rows[0]["end_us"] = 5009
        self.assertEqual(p.burst_count(rows), 0)

    def test_fixture_delay_only_on_request(self):
        import contextlib
        from types import SimpleNamespace
        from pathlib import Path
        from unittest.mock import patch
        for enabled in [False, True]:
            args = SimpleNamespace(bin_dir=Path("."), smoke=True, fixture_delay=enabled)
            @contextlib.contextmanager
            def child(cmd, **kwargs):
                self.assertEqual("--pacing-delay" in cmd, enabled)
                yield SimpleNamespace(stdout=SimpleNamespace(readline=lambda: b"123 456"), kill=None)
            with patch.object(p.lab, "child", child), p.lab.replicas(args, diagnostic=True):
                pass
