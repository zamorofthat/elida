import itertools
import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

import pacing as p


def history():
    # Four simultaneous releases, then two entrants before either gets a slot.
    # The fifth timer wakes late. The sixth target expires in the queue.
    first = dict(replica="gpu-a", pace_entry_us=10, pace_target_us=10, pace_active=0,
                 pace_head_us=10, pace_arm_us=0, pace_wake_us=0, pace_release_us=10,
                 pace_wait_ns=0, dispatch_us=11, pace_snapshot_ns=0, pace_release_ns=0,
                 pace_prior=0, pace_recent=0, pace_eligible=False, pace_order=1)
    rows = [dict(first, pace_order=i+1, pace_prior=i, pace_active=i, pace_recent=min(2, i))
            for i in range(4)]
    timed = dict(first, pace_active=4, pace_prior=4, pace_recent=2, pace_eligible=True,
                 pace_target_us=2010, pace_head_us=20, pace_arm_us=23, pace_wake_us=5011,
                 pace_release_us=5011, pace_wait_ns=5001000, pace_order=5,
                 pace_release_ns=5001000, dispatch_us=5020)
    queued = dict(timed, pace_target_us=3510, pace_head_us=5011, pace_arm_us=0,
                  pace_wake_us=0, pace_order=6)
    return rows + [timed, queued]


def trials():
    return [dict(**spec, trace=str(i), p50_ms=10 if spec["profile"] == "paced" else 12,
                 p95_ms=25, rps=200, uncached_tokens=100, late=0 if spec["fixed"] else None,
                 switches=0, bursts=0, gap_us=5, context_mean=None, mean_wait_ms=0,
                 max_wait_ms=0, overshoots=0, delayed=0, timers_armed=0, queue_only=0,
                 queue_over_5ms=0, timer_over_5ms=0, unattributed_over_5ms=0)
            for i, spec in enumerate(p.matrix())]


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
        rows = history() + [dict(r, replica="gpu-b") for r in history()]
        stats = p.pacing_stats(rows[::-1], True)
        self.assertEqual(stats["overshoots"], 4)
        self.assertEqual(stats["max_wait_ms"], 5.001)
        self.assertEqual(stats["cap_hits"], 2)
        self.assertEqual(stats["delayed"], 4)
        self.assertEqual(stats["timers_armed"], 2)
        self.assertEqual(stats["queue_only"], 2)
        self.assertEqual(stats["queue_over_5ms"], 2)
        self.assertEqual(stats["timer_over_5ms"], 2)
        self.assertEqual(stats["unattributed_over_5ms"], 0)

    def test_reject_malformed_traces(self):
        rows = history()
        for bad in (rows + [rows[0]], rows[1:], [{}], [dict(rows[4], pace_order=1)]):
            with self.assertRaises(ValueError):
                p.pacing_stats(bad, True)
        with self.assertRaises(ValueError):
            p.pacing_stats(rows, False)
        for change in (dict(pace_target_us=3511), dict(pace_release_us=2009),
                       dict(dispatch_us=5000), dict(pace_wait_ns=0), dict(pace_active=3),
                       dict(pace_head_us=9), dict(pace_arm_us=19), dict(pace_wake_us=2009),
                       dict(pace_wake_us=5012), dict(pace_active=5), dict(pace_prior=5),
                       dict(pace_recent=1), dict(pace_eligible=False), dict(pace_target_us=1910),
                       dict(pace_snapshot_ns=5010000), dict(pace_release_ns=-1)):
            with self.subTest(change=change), self.assertRaises(ValueError):
                p.pacing_stats(rows[:4] + [dict(rows[4], **change)], True)
        del rows[0]["pace_snapshot_ns"]
        with self.assertRaises(ValueError):
            p.pacing_stats(rows, True)

    def test_no_false_pass_when_active_count_jumps(self):
        rows = history()
        rows[3]["pace_active"] = 0
        with self.assertRaises(ValueError):
            p.pacing_stats(rows, True)

    def test_release_during_queue_wait_cannot_change_eligibility(self):
        # Same sequence as TestLabPacingEntryWindow, on the replica clock.
        rows = history()[:4]
        fifth = dict(rows[0], pace_active=4, pace_prior=4, pace_order=5, pace_recent=2,
                     pace_eligible=True, pace_snapshot_ns=4500000, pace_release_ns=4500000)
        sixth = dict(fifth, pace_active=5, pace_prior=5, pace_order=6, pace_snapshot_ns=4750000,
                     pace_release_ns=6500000, pace_target_us=1760, pace_arm_us=10,
                     pace_wake_us=1760, pace_release_us=1760, pace_wait_ns=1750000, dispatch_us=1761)
        seventh = dict(fifth, pace_active=5, pace_prior=5, pace_order=7, pace_recent=1,
                       pace_eligible=False, pace_snapshot_ns=5500000, pace_release_ns=6500000,
                       pace_head_us=1010, pace_release_us=1010, pace_wait_ns=1000000, dispatch_us=1011)
        rows.extend([fifth, sixth, seventh])
        stats = p.pacing_stats(rows, True)
        self.assertEqual((stats["timers_armed"], stats["queue_only"]), (1, 1))
        seventh.update(pace_recent=2, pace_eligible=True,
                       pace_target_us=3010, pace_arm_us=1010, pace_wake_us=3010,
                       pace_release_us=3010, pace_wait_ns=3000000, pace_release_ns=8500000,
                       dispatch_us=3011)
        with self.assertRaisesRegex(ValueError, "eligibility"):
            p.pacing_stats(rows, True)

    def test_unattributed_overrun_is_preserved(self):
        first = dict(history()[0], pace_release_us=5011, pace_wait_ns=5001000,
                     pace_release_ns=5001000, dispatch_us=5012)
        stats = p.pacing_stats([first], True)
        self.assertEqual(stats["unattributed_over_5ms"], 1)

    def test_control_markers_must_be_zero(self):
        row = dict.fromkeys(history()[0], 0)
        row.update(replica="gpu-a", pace_eligible=False, dispatch_us=12)
        self.assertEqual(p.pacing_stats([row], False)["delayed"], 0)
        for key in ("pace_wake_us", "pace_snapshot_ns", "pace_eligible"):
            with self.assertRaises(ValueError):
                p.pacing_stats([dict(row, **{key: True if key == "pace_eligible" else 1})], False)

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

    def test_complete_matrix_requires_unique_pairs(self):
        rows = trials()
        with TemporaryDirectory() as tmp:
            for bad in (rows[:-1], rows[:7]+rows[8:], rows+[rows[0]], [rows[1]]+rows[1:]):
                with self.assertRaises(ValueError):
                    p.report(Path(tmp), dict(status="complete", kind="GPU", trials=bad))

    def test_paired_directions_and_partial_results(self):
        with TemporaryDirectory() as tmp:
            data = dict(status="incomplete", kind="simulation", trials=trials()[:17])
            p.report(Path(tmp), data)
            self.assertIsNone(data["screen"][8])
            data.update(status="schedule missed", trials=trials())
            data["trials"][-1]["late"] = 1
            p.report(Path(tmp), data)
            saved = json.loads((Path(tmp)/"pacing.json").read_text())
            self.assertEqual(saved["vs_prefix"]["32"]["directions"]["p50_ms"]["better"], 6)
            self.assertEqual(saved["screen"]["16"]["directions"]["rps"]["equal"], 6)
            self.assertIsNone(saved["comparisons"][-1]["change_pct"])
            self.assertIn("excluded", (Path(tmp)/"pacing.md").read_text())
