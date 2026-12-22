import itertools
import unittest

import pacing as p


def row(order=1):
    return dict(replica="gpu-a", pace_entry_us=10, pace_target_us=3510,
                pace_active=4, pace_head_us=20, pace_arm_us=23, pace_wake_us=5009,
                pace_release_us=5011, pace_wait_ns=5001000, pace_order=order, dispatch_us=5020)


class PacingTests(unittest.TestCase):
    def test_order(self):
        order = p.matrix()
        self.assertEqual(len(order), 57)
        for workers in (8, 16, 32):
            block = [t for t in order if t["workers"] == workers and not t["fixed"]]
            self.assertEqual(len(block), 18)
            self.assertEqual({tuple(t["profile"] for t in block[i:i+3]) for i in range(0, 18, 3)},
                         set(itertools.permutations(["baseline", "prefix", "paced"])))
        self.assertTrue(all(t["fixed"] == (i >= 54) for i,t in enumerate(order)))

    def test_timer_overshoot_is_visible(self):
        stats = p.pacing_stats([row(), dict(row(), replica="gpu-b"), row(2)], True)
        self.assertEqual(stats["overshoots"], 3)
        self.assertEqual(stats["max_wait_ms"], 5.001)
        self.assertEqual(stats["cap_hits"], 3)

    def test_reject_malformed_traces(self):
        for rows in ([row(),row()], [row(2)], [dict(row(), pace_target_us=3511)],
                     [dict(row(), pace_release_us=3509)], [dict(row(), dispatch_us=5000)],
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

    def test_screen_requires_all_six_pairs_at_each_load(self):
        good = dict(p50_ms=-1, p95_ms=0, rps=10, uncached_tokens=-30)
        self.assertTrue(p.screen([good] * 6)["meets_targets"])
        for key, value in dict(p50_ms=0, p95_ms=.01, rps=9.99, uncached_tokens=-29.99).items():
            self.assertFalse(p.screen([dict(good, **{key: value})] * 6)["meets_targets"])
        for pairs in ([good] * 5, [good] * 5 + [None], [dict(good, rps=None)] * 6):
            self.assertIsNone(p.screen(pairs))

    def test_pressure_and_timer_evidence(self):
        for bad in (dict(pace_active=3), dict(pace_head_us=9), dict(pace_arm_us=19),
                    dict(pace_wake_us=3509), dict(pace_wake_us=5012)):
            with self.assertRaises(ValueError):
                p.pacing_stats([dict(row(), **bad)], True)
        queued = dict(row(), pace_head_us=5011, pace_arm_us=0, pace_wake_us=0)
        stats = p.pacing_stats([dict(row(), pace_wake_us=5011), dict(queued, pace_order=2)], True)
        self.assertEqual(stats["queue_over_5ms"], 1)
        self.assertEqual(stats["timer_over_5ms"], 1)
