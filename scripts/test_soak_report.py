import contextlib
import io
import unittest

from soak_report import assess


def run(rows, seconds=86400):
    with contextlib.redirect_stdout(io.StringIO()):
        return assess(rows, seconds, seconds // 4, 20, seconds // 2, 1, "no", "403", "0")


class SoakReportTest(unittest.TestCase):
    def setUp(self):
        self.rows = [dict(kind="interval", elapsed_sec=t, sent=500, errors=0, dropped=0,
                          active_sessions=200, goroutines=40, heap_live_bytes=100)
                     for t in range(10, 86400, 10)]
        self.rows.append(dict(kind="summary", elapsed_sec=86400, sent=4320000, ok=4320000,
                              errors=0, dropped=0, p50_ms=1, p95_ms=2, p99_ms=3))

    def test_no_load_or_incomplete_run(self):
        for rows in ([], self.rows[:-1], self.rows[-1:], self.rows[:10]+self.rows[-1:]):
            with self.assertRaises(ValueError):
                run(rows)

    def test_smoke_is_not_endurance(self):
        self.assertIn("unverified", run(self.rows[:11]+self.rows[-1:], 120))

    def test_exclude_planned_outage_and_match_heap(self):
        self.rows[2160]["errors"] = 500
        for r in self.rows[-360:-1]:
            r["heap_live_bytes"] = 110
        self.assertIn("endurance workload passed", run(self.rows))
        for field, value in (("heap_live_bytes", 111), ("active_sessions", 190),
                             ("heap_live_bytes", 0), ("control_error", "unavailable")):
            with self.subTest(field=field, value=value), self.assertRaises(ValueError):
                rows = self.rows[:-360] + [dict(r, **{field: value}) for r in self.rows[-360:-1]] + self.rows[-1:]
                run(rows)

    def test_dropped_arrivals_count_once(self):
        for r in self.rows[1:]:
            r["dropped"] = 1
        self.assertIn("passed", run(self.rows))
        self.rows[-1]["dropped"] = 5000
        with self.assertRaises(ValueError):
            run(self.rows)
