import unittest

import aiperf_replay as ap
import diagnostics as d


def entry(turn, start):
    return dict(metadata=dict(conversation_id="lab-0", turn_index=turn, request_start_ns=start,
                              request_end_ns=start + 2000000),
                metrics=dict(usage_prompt_tokens={"value": 10}, usage_prompt_cache_read_tokens={"value": 4},
                             time_to_first_token={"unit": "ms", "value": 1}))


class ExportTests(unittest.TestCase):
    plan = [[(0, 0, 0), (10, 0, 1)]]
    assigned = {(0, 0): "gpu-a", (0, 1): "gpu-b"}

    def test_reversed_export_and_clock(self):
        for error in (-5000001, -5000000, 5000000, 5000001):
            (rows,), seconds = ap.validate_export([entry(1, 12000000+error), entry(0, 2000000)],
                                                  self.plan, self.assigned)
            self.assertAlmostEqual(seconds, (12000000+error)/1e9)
            summary = d.timing(rows, 5, independent=True)
            self.assertEqual(summary["clock_origin"], "first_send")
            self.assertEqual(summary["late"], int(abs(error) > 5000000))
            self.assertEqual(rows[1]["lag_ms"], error/1e6)
            self.assertIsNone(rows[1]["ready_ns"])
            self.assertEqual(rows[0]["done_ns"], 2000000)
            with self.assertRaises(ValueError):
                d.join(rows, [dict(session=0, attempts=1, replica="gpu-b", start_us=i, decision_us=0,
                                   dispatch_us=1, first_us=2, end_us=3) for i in range(2)])

    def test_incomplete_or_overlapping(self):
        missing = entry(1, 12000000)
        del missing["metrics"]["time_to_first_token"]
        bad = entry(1, 12000000)
        bad["metrics"]["usage_prompt_tokens"]["value"] = 3
        for row in [missing, bad, entry(0, 12000000), entry(1, 3000000)]:
            with self.assertRaises(ValueError):
                ap.validate_export([entry(0, 2000000), row], self.plan, self.assigned)

    def test_ttft_bound(self):
        long = entry(1, 12000000)
        long["metrics"]["time_to_first_token"]["value"] = 2.000001
        with self.assertRaises(ValueError):
            ap.validate_export([entry(0, 2000000), long], self.plan, self.assigned)
