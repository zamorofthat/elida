import json
import os
import subprocess
import unittest
from unittest import mock

import run


class Suite(unittest.TestCase):
    def setUp(self):
        self.plan = dict(
            workload_sha256="a"*64, evaluator_version="checks-v1",
            baseline=dict(agent="coding", agent_version="1", model="m1", config_version="r1"),
            candidate=dict(agent="coding", agent_version="2", model="m2", config_version="r2"),
            budget=dict(max_duration_ms=2000, max_requests=5), tasks=["compile"], repeats=3)
        self.jobs = []
        self.outcomes = []
        self.plans = []

    def api(self, path, body=None):
        if path == "/control/comparisons":
            self.plans.append(json.loads(json.dumps(body)))
            return {"status": "ready_for_review" if body["pairs"] else "incomplete"}
        if body is None:
            self.assertTrue(path.startswith("/control/outcomes?execution_id="))
            return {"start_time": "2026-12-01T10:00:00Z", "outcome": None}
        self.assertEqual(path, "/control/outcomes")
        self.outcomes.append(body)
        return body

    def driver(self, job):
        self.jobs.append(job)
        return dict(**job["revision"], evaluator_version=job["evaluator_version"],
                    status="passed", isolation="passed", enforcement="passed", cost_usd_micros=0)

    def test_matched_schedule(self):
        result = run.suite(self.plan, self.api, self.driver, wait=0)
        self.assertEqual([j["revision"]["model"] for j in self.jobs], ["m1","m2","m2","m1","m1","m2"])
        self.assertEqual(len({j["execution_id"] for j in self.jobs}), 6)
        self.assertEqual(self.plans[0]["pairs"], [])
        self.assertEqual(self.plans[-1], result["comparison"])
        self.assertEqual(result["report"]["status"], "ready_for_review")
        self.assertEqual(len(self.outcomes), 6)
        for i, outcome in enumerate(self.outcomes):
            trial = outcome["trial"]
            self.assertEqual(trial["repeat"], 1+i//2)
            self.assertEqual(trial["budget"], self.plan["budget"])
            self.assertGreaterEqual(trial["elapsed_ms"], 1)
            self.assertEqual(outcome["cost_usd_micros"], 0)
            self.assertEqual(outcome["execution_id"], self.jobs[i]["execution_id"])

    def test_failed_job_cannot_remove_a_pair_or_inject_fields(self):
        def adapter(job):
            data = self.driver(job)
            if job["repeat"] == 1:
                return dict(data, prompt="NO_ECHO")
            if job["repeat"] == 2:
                raise subprocess.TimeoutExpired("NO_ECHO", 1)
            return data
        result = run.suite(self.plan, self.api, adapter, wait=0)
        self.assertEqual(len(self.outcomes), 2)
        self.assertEqual(len(result["comparison"]["pairs"]), 3)
        self.assertIsNone(result["comparison"]["pairs"][0]["candidate"])
        self.assertEqual(len(result["errors"]), 4)
        self.assertNotIn("NO_ECHO", json.dumps(result))

    def test_invalid_verdict_leaves_other_pairs_visible(self):
        def invalid(job):
            data = self.driver(job)
            if job["repeat"] == 1:
                data["status"] = "NO_ECHO"
            return data

        def validate(path, body=None):
            if body and body.get("status") == "NO_ECHO":
                raise run.RejectedVerdict()
            return self.api(path, body)
        result = run.suite(self.plan, validate, invalid, wait=0)
        self.assertEqual(len(self.outcomes), 4)
        self.assertEqual(len(result["errors"]), 2)
        self.assertNotIn("NO_ECHO", json.dumps(result))

    def test_invalid_plan_does_not_launch(self):
        def reject(*args):
            raise ValueError("invalid plan")
        with self.assertRaises(ValueError):
            run.suite(self.plan, reject, self.driver, wait=0)
        self.assertFalse(self.jobs)

    def test_missing_history_remains_unknown(self):
        def no_history(path, body=None):
            if body is None:
                return None
            return self.api(path, body)
        result = run.suite(self.plan, no_history, self.driver, wait=0)
        self.assertFalse(self.outcomes)
        self.assertEqual(len(result["errors"]), 6)

    @mock.patch.dict(os.environ, ELIDA_CI_REPORTER_KEY="secret", ELIDA_CONTROL_API_KEY="admin", ELIDA_REVIEWER_KEY="review")
    @mock.patch("run.subprocess.run")
    def test_driver_does_not_receive_control_credentials(self, command):
        command.return_value.stdout=b'{}'
        run.invoke(["driver"], {"budget": self.plan["budget"]})
        kwargs = command.call_args.kwargs
        self.assertNotIn("ELIDA_CI_REPORTER_KEY", kwargs["env"])
        self.assertNotIn("ELIDA_CONTROL_API_KEY", kwargs["env"])
        self.assertFalse("ELIDA_REVIEWER_KEY" in kwargs["env"])
        self.assertEqual(kwargs["timeout"], 2)
