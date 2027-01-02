import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import lab
import stress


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

    def test_agents_share_history_and_fork(self):
        first, different, sibling = lab.agents(3, 9)
        self.assertEqual(first[:3], sibling[:3])
        self.assertNotEqual(first[3], sibling[3])
        self.assertNotEqual(first[0], different[0])
        self.assertEqual(len(first[0]["messages"]), 2)
        self.assertEqual(first[-1]["tools"][0]["function"]["name"], "read_file")
        call, reply = first[-1]["messages"][-4:-2]
        self.assertEqual(call["tool_calls"][0]["id"], reply["tool_call_id"])

    def test_candidates_use_their_own_repeats(self):
        base = dict(requests=100, timed=100, reported=100, p50_ms=100, p95_ms=200, rps=10)
        rows = [dict(base, mode="sticky", p50_ms=180, rps=5),
                dict(base, mode="affinity", p50_ms=80),
                dict(base, mode="prefix", p50_ms=82),
                dict(base, mode="events", p50_ms=75, backends={"gpu-a": 100}, events={}),
                dict(base, mode="baseline")]
        lab.score(rows, False)
        self.assertEqual(rows[0]["verdict"], "reference")
        self.assertEqual(lab.candidates(rows), {"affinity": True, "prefix": False, "events": False})
        rows[3]["events"] = {"gpu-a": {"BlockStored": 1}}
        lab.score(rows, False)
        self.assertTrue(lab.candidates(rows)["events"])
        probes = dict(pressure=dict(prefix=dict(passed=True), events=dict(passed=False), passed=False),
                      skew=dict(passed=True), recovery=dict(passed=True))
        self.assertFalse(lab.candidates(rows, probes)["events"])
        repeat = [dict(r) for r in rows]
        repeat[1]["p50_ms"], repeat[2]["p50_ms"] = 90, 75
        lab.score(repeat, False)
        self.assertFalse(any(lab.candidates(rows + repeat, probes).values()))
        probes["recovery"]["passed"] = False
        self.assertFalse(any(lab.candidates(rows, probes).values()))

    def test_pressure_is_scored_per_candidate(self):
        rows = [dict(mode=name, checks={"timing": True}) for name in lab.MODES[2:]]
        probes = dict(pressure=dict(prefix=dict(passed=False), events=dict(passed=True), passed=False),
                      skew=dict(passed=True), recovery=dict(passed=True))
        self.assertEqual(lab.candidates(rows, probes), {"affinity": True, "prefix": False, "events": True})

    def test_queue_sample_ignores_timestamp(self):
        metrics = b'vllm:num_requests_waiting{model_name="lab model"} 0 1700000000000\nvllm:num_requests_waiting 1 1700000000010\n'
        with patch.object(stress, "read_local", return_value=metrics):
            self.assertEqual(stress.waiting(8000), 1)

    def test_recovery_requires_failover_and_isolation(self):
        for reason, cold, expected in [("failover", 0, True), ("session", 0, False),
                                       ("failover", 10, False), ("failover", None, False)]:
            history = {"gpu-b": [reason, "session"]}
            samples = [dict(backend=name, ttft_ms=5, cached_prompt_tokens=count)
                       for name, count in zip(["gpu-a", None, None, "gpu-b", "gpu-b"],
                                              [0, 0, 100, cold, 100])]
            with patch.object(lab.kv, "send", side_effect=samples), \
                    patch.object(stress, "routes", return_value=history):
                result = stress.recovery("local", "api", dict(KV_KEY_A="a", KV_KEY_B="b"),
                                         lambda: None)
                self.assertEqual(result["passed"], expected)

    def test_pressure_requires_removals_on_both_replicas(self):
        env = dict(KV_KEY_A="a")
        for stored, removed, score, expected in [(10, 1, .25, False), (11, 0, .25, False),
                                                (11, 1, 1, False), (11, 1, .25, True)]:
            sent = []
            records = {"gpu-a": [dict(route_reason="load", affinity_score=0),
                                 dict(route_reason="session", affinity_score=score)]}
            counts = {name: {"BlockStored": 10, "BlockRemoved": 1} for name in lab.REPLICAS}
            counts["gpu-b"].update(BlockStored=stored, BlockRemoved=removed)
            hits = iter([0, 100] * 4)

            def send(url, key, session, body, replica=None):
                sent.append(session)
                return dict(backend=replica, ttft_ms=1, cached_prompt_tokens=next(hits) if session == "sentinel" else 0)

            def snapshot(api, env):
                if len(sent) == 5:
                    return {"gpu-b": {"BlockStored": 10}}
                self.assertEqual(sent[-1], "pressure-31", "replay polluted pressure evidence")
                return counts

            with patch.object(lab.kv, "send", side_effect=send), \
                    patch.object(stress, "event_counts", side_effect=snapshot), \
                    patch.object(stress.time, "monotonic", side_effect=[0, 2]), \
                    patch.object(stress, "route_records", return_value=records), \
                    patch.object(stress, "verify"):
                self.assertEqual(stress.pressure("local", "api", env)["passed"], expected)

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
