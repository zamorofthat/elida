import json
import unittest
from unittest.mock import patch

import diagnostics as d


class DiagnosticsTests(unittest.TestCase):
    def test_schedule_has_fixed_offsets_and_ordered_turns(self):
        plan = d.schedule([[1, 2], [3, 4], [5, 6]], 2, 100)
        self.assertEqual(plan, [[(0, 0, 0), (150, 0, 1), (200, 2, 0), (350, 2, 1)],
                                [(50, 1, 0), (100, 1, 1)]])
        self.assertEqual(d.targets(plan, "baseline"),
                         {(0, 0): "gpu-a", (1, 0): "gpu-b", (0, 1): "gpu-b",
                          (1, 1): "gpu-a", (2, 0): "gpu-a", (2, 1): "gpu-b"})

    def test_assignments_follow_request_identity_and_reject_failover(self):
        rows = [dict(session=0, turn=0, backend="gpu-b"),
                dict(session=0, turn=1, backend="gpu-a")]
        traces = [dict(session=0, start_us=t, replica=gpu, attempts=1, dispatch_us=5,
                       first_us=10, decision_us=2, end_us=20, reason="explicit")
                  for t, gpu in [(200, "gpu-a"), (100, "gpu-b")]]
        joined = d.join(rows, traces)
        self.assertEqual([r["start_us"] for r in joined], [100, 200])
        for invalid in [traces[:1], traces * 2, [traces[0], dict(traces[1], attempts=2)],
                        [traces[0], dict(traces[1], first_us=0)],
                        [traces[0], dict(traces[1], replica="gpu-a")]]:
            with self.assertRaises(ValueError):
                d.join(rows, invalid)

    def test_parse_only_numeric_iteration_data(self):
        line = ("2026-12-21T14:20:01.100Z INFO Iteration(12): 3 context requests, "
                "55 context tokens, 4 generation requests, 4 generation tokens, "
                "iteration elapsed time: 4.57 ms, GPU KV cache usage: 10%")
        batch = d.iteration(line)
        self.assertEqual((batch["context"], batch["generation"], batch["elapsed_ms"]), (3, 4, 4.57))
        self.assertIsNone(d.iteration("unrelated private data"))
        self.assertIsNone(d.iteration(line + " (dummy)"))
        self.assertIsNone(d.iteration(line.split(", iteration elapsed")[0])["elapsed_ms"])

    def test_metrics_use_deltas_and_detect_resets_or_missing_samples(self):
        def sample(n, seconds):
            return d.metrics(('vllm:request_queue_time_seconds_count{engine="0"} %d\n'
                              'vllm:request_queue_time_seconds_sum{engine="0"} %s\n'
                              'vllm:num_requests_running{engine="0"} 6\n'
                              'vllm:request_queue_time_seconds_bucket{le="1"} 42\n'
                              % (n, seconds)).encode())
        before, after = sample(8, .20), sample(10, .26)
        self.assertEqual(after["num_requests_running"], 6)
        self.assertAlmostEqual(d.mean_ms(before, after, "request_queue_time_seconds", 2), 30)
        for a, b in [(after, before), (before, before), ({}, after), (before, sample(9, .26))]:
            self.assertIsNone(d.mean_ms(a, b, "request_queue_time_seconds", 2))

    def test_cache_off_keeps_isolation_and_requires_zero(self):
        for counts in ([0] * 4, [0, None, 0, 0], [0, 1, 0, 1], [False] * 4):
            replies = [dict(backend=gpu, cached_prompt_tokens=n)
                       for gpu in d.lab.REPLICAS for n in counts]
            with patch.object(d.kv, "send", side_effect=replies):
                env = dict(KV_KEY_A="a", KV_KEY_B="b")
                if counts[0] is not False and counts == [0] * 4:
                    d.lab.verify("local", env, cache_off=True)
                else:
                    with self.assertRaises(RuntimeError):
                        d.lab.verify("local", env, cache_off=True)

    def test_late_fixed_trials_excluded(self):
        self.assertFalse(d.comparable({"late": 1}, {"late": 0}))
        self.assertTrue(d.comparable({"late": 0}, {"late": 0}))

    def test_peak_concurrency_uses_overlapping_dispatches(self):
        rows = [dict(start_us=start, dispatch_us=10, end_us=100, replica=gpu)
                for start, gpu in [(0, "gpu-a"), (50, "gpu-a"), (90, "gpu-a"), (30, "gpu-b")]]
        self.assertEqual(d.peak_inflight(rows, "gpu-a"), 2)
        self.assertEqual(d.peak_inflight(rows, "gpu-b"), 1)
        self.assertEqual(d.peak_inflight([], "gpu-b"), 0)

    def test_cache_override_is_confined_to_diagnostic_stack(self):
        cmd = ["--model", "test", "--enable-prefix-caching"]
        for off in (True, False):
            result = d.lab.diagnostic_command(cmd, off)
            self.assertEqual(result[2], "--disable-prefix-caching" if off else "--enable-prefix-caching")
            self.assertEqual(result[-1], "--enable-logging-iteration-details")
            self.assertEqual(cmd, ["--model", "test", "--enable-prefix-caching"])

    def test_gpu_measurement_requires_complete_phase_and_batch_evidence(self):
        from pathlib import Path
        from tempfile import TemporaryDirectory
        from types import SimpleNamespace
        from contextlib import contextmanager

        @contextmanager
        def proxy(args, endpoints, config, output):
            output.write(b'KV_TRACE {"session":0,"replica":"gpu-a","attempts":1,"reason":"load",'
                         b'"start_us":42,"dispatch_us":30,"decision_us":1,"first_us":40,"end_us":50}\n')
            yield "url", None, {}

        def counters(n):
            return {gpu: {phase + suffix: val for phase in d.PHASES
                          for suffix, val in [("_count", n), ("_sum", .005 * n)]}
                    for gpu in d.lab.REPLICAS}

        args = SimpleNamespace(smoke=False, tolerance_ms=5)
        rows = [dict(session=0, turn=0, backend=None, ttft_ms=1, prompt_tokens=1,
                     cached_prompt_tokens=0, due_ns=0, ready_ns=-1, wake_ns=0, send_ns=1,
                     first_text_ns=1000001, done_ns=1000002, lane=0)]
        batches = [dict(replica="gpu-a", context=1, generation=3)]
        with (TemporaryDirectory() as tmp, patch.object(d.lab, "gateway", proxy),
              patch.object(d.lab, "verify", return_value={}), patch.object(d.time, "sleep"),
              patch.object(d, "measure") as measure):
            inputs = (args, {}, [[{}]], [[(0, 0, 0)]], "prefix", {(0, 0): None}, Path(tmp) / "trace.json", False)
            measure.return_value = rows, 3.0, counters(3), counters(4), [], batches
            summary, destinations = d.trial(*inputs)
            trace = json.loads(inputs[6].read_text())
            self.assertEqual(trace["elapsed_s"], 3.0)
            self.assertEqual(summary["rps"], len(trace["requests"]) / trace["elapsed_s"])
            self.assertEqual(destinations, {(0, 0): "gpu-a"})
            self.assertEqual(summary["replicas"]["gpu-a"]["request_prefill_time_mean_ms"], 5)
            self.assertEqual(summary["replicas"]["gpu-a"]["batch_p50"], 4)
            for after, steps in [(counters(5), batches), (counters(4), [])]:
                measure.return_value = rows, 1, counters(3), after, [], steps
                with self.assertRaisesRegex(RuntimeError, "incomplete vLLM"):
                    d.trial(*inputs)

    def test_fixed_clock_starts_after_workers_ready(self):
        import time
        original = d.kv.timed_replay
        ready = []

        def delayed(lanes, workers, work):
            def slow(item):
                if item[0] == 1:
                    time.sleep(.02)
                ready.append(time.monotonic_ns())
                return work(item)
            return original(lanes, workers, slow)

        with patch.object(d.kv, "timed_replay", delayed):
            starts, _ = d.replay_workers([[], []], 2, False, lambda item, origin: origin)
        self.assertEqual(starts[0], starts[1])
        self.assertGreaterEqual(starts[0], max(ready))

    def test_deadline_boundary(self):
        row = dict(due_ns=0, prior_done_ns=None, ready_ns=-1, wake_ns=0,
                   send_ns=5000001, first_text_ns=8000000, done_ns=9000000)
        for changes, cause in [({"send_ns": 5000000}, None), ({}, "dispatch"),
                               ({"wake_ns": 5000001}, "wake"),
                               ({"ready_ns": 5000001, "wake_ns": 5000001}, "prepare")]:
            self.assertEqual(d.classify_send(dict(row, **changes), 5000000), cause)
        for bad in [dict(send_ns=-1), dict(first_text_ns=10), dict(done_ns=None)]:
            with self.assertRaises(ValueError):
                d.classify_send(dict(row, **bad), 5000000)
        self.assertEqual(d.classify_send({"lag_ms": 6}, 5000000), "unknown")

    def test_lane_rollover(self):
        plan = d.schedule([[1], [2]], 1, 200)
        sends = [dict(send_ns=t, first_text_ns=t+1, done_ns=t+duration)
                 for t, duration in [(6000000, 200000000), (207000000, 10)]]
        with (patch.object(d.kv, "send_prepared", side_effect=sends),
              patch.object(d.time, "monotonic_ns", side_effect=[1, 206000001, 206000002])):
            rows = d.fixed_lane((0, plan[0], object(), -1), 0, lambda i, j: object())
        summary = d.timing(rows, 5)
        self.assertEqual(rows[1]["due_ns"], 200000000)
        self.assertEqual(rows[1]["prior_lag_ns"], 6000000)
        self.assertEqual(summary["causes"], {"dispatch": 1, "prior_response": 1})
        offsets = [x[0] for x in d.schedule([[1]*3]*32, 32, 200)[1]]
        self.assertEqual(offsets, [6.25, 200, 406.25])

    def test_pair_exclusions(self):
        a = dict(p50_ms=4, late=None)
        self.assertEqual(d.pair_change(a, dict(a, p50_ms=5))["change_ms"], -1)
        bad = d.pair_change(dict(a, late=0), dict(a, late=1))
        self.assertIsNone(bad["change_ms"])
        self.assertIn("late", bad["excluded"])

    def test_setup_abort(self):
        with self.assertRaises(Exception):
            d.replay_workers([[], []], 2, False, lambda *_: None, setup=lambda _: 1 / 0)

    def test_sleep_is_bounded_and_rechecks_deadline(self):
        now = 0

        def sleep(seconds):
            nonlocal now
            self.assertGreater(seconds, 0)
            self.assertLessEqual(seconds, .030)
            now += round(seconds * 1e9) + 100000

        with (patch.object(d.time, "sleep", sleep), patch.object(d.time, "monotonic_ns", lambda: now),
              patch.object(d.kv, "send_prepared", return_value=dict(send_ns=200100000, done_ns=201000000))):
            rows = d.fixed_lane((0, [(200, 0, 0)], object(), -1), 0, None)
        self.assertGreaterEqual(rows[0]["wake_ns"], 200000000)

    def test_fixed_gc_restored_on_failure(self):
        import gc
        for closed in (False, True):
            def run(*args):
                self.assertEqual(gc.isenabled(), closed)
                raise RuntimeError("interrupted")
            with self.assertRaisesRegex(RuntimeError, "interrupted"):
                d.replay_workers([[]], 1, closed, run)
            self.assertTrue(gc.isenabled())

    def test_report_keeps_closed_delta_on_fixed_miss(self):
        import json
        from pathlib import Path
        from tempfile import TemporaryDirectory

        def trial(args, endpoints, sessions, plan, mode, assigned, path, cache_off):
            late = None if mode.startswith("closed-") else int(mode == "baseline")
            row = dict(mode=mode, late=late, p50_ms=1 if mode.endswith("prefix") else 2,
                       replicas={"gpu-a": dict(requests=1)}, decision_us_p50=1,
                       dispatch_us_p50=2, upstream_us_p50=3)
            return row, assigned

        with (TemporaryDirectory() as tmp, patch.object(d.lab, "HERE", Path(tmp)),
              patch.object(d.lab, "replicas") as replicas, patch.object(d, "trial", trial),
              patch.object(d.signal, "signal"), patch.dict(d.os.environ),
              patch.object(d.subprocess, "check_output", return_value="revision"),
              patch("sys.argv", ["lab", "--smoke", "--diagnose", "--bin-dir", tmp])):
            (Path(tmp)/"elida").touch()
            replicas.return_value.__enter__.return_value = ({}, None)
            self.assertEqual(d.main(), 1)
            folder, = (Path(tmp)/"results").iterdir()
            data = json.loads((folder/"diagnostic.json").read_text())
            self.assertEqual(data["status"], "schedule missed")
            self.assertEqual(data["comparisons"][0]["change_ms"], -1)
            self.assertIsNone(data["comparisons"][1]["change_ms"])
            self.assertIn("late send", (folder/"diagnostic.md").read_text())

    def test_explicit_assignment_must_have_explicit_trace(self):
        row = dict(session=0, turn=0, backend="gpu-a")
        trace = dict(session=0, replica="gpu-a", start_us=123, attempts=1, dispatch_us=2,
                     first_us=5, decision_us=0, end_us=12, reason="load")
        with self.assertRaisesRegex(ValueError, "explicit"):
            d.join([row], [trace], assigned={(0, 0): "gpu-a"})
