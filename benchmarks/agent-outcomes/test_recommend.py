import json
import unittest

import recommend


def experiment(identity="try-1", decision="accepted"):
    return dict(experiment_id=identity, problem_id="spill", decision=decision, source="comparison",
                workload_sha256="a"*64, baseline_revision="r1", candidate_revision="r2",
                recorded_at="2026-12-22T20:00:00.123456789Z", change="NO_ECHO",
                reason="run command NO_ECHO", comparison=dict(pairs=["NO_ECHO"], evaluator_version="eval-1"),
                comparison_report=dict(status="ready_for_review", matched=3, unknown=0, wins=1,
                                       losses=0, pairs=["NO_ECHO"], p95_duration_change_ms=-10,
                                       cost_per_success_change_usd_micros=None))


class Recommendations(unittest.TestCase):
    def test_export_drops_free_text_and_execution_data(self):
        pages = [{"experiments": [experiment("new")], "next_before": "new"},
                 {"experiments": [experiment("old", "rejected")]}]
        def api(path):
            self.assertTrue(path.startswith("/control/experiments?problem_id=spill"))
            if len(pages) == 1:
                self.assertIn("before=new", path)
            return pages.pop(0)
        history = recommend.export(api, "spill")
        self.assertEqual(len(history["experiments"]), 2)
        self.assertNotIn("NO_ECHO", json.dumps(history))
        for objective in ["latency", "success"]:
            proposal = recommend.suggest(history, "r1", "r2", objective, "draft-1")
            self.assertEqual(proposal["evidence"]["experiment_id"], "new")
            self.assertEqual(proposal["evidence"]["recorded_at"], experiment()["recorded_at"])
            self.assertEqual(proposal["rollback_revision"], "r1")
            self.assertNotIn("action", proposal)
        self.assertIsNone(recommend.suggest(history, "r1", "r2", "cost", "draft-1"))

    def test_does_not_cherry_pick_old_success(self):
        for edit in [dict(decision="held"), dict(decision="rejected"),
                     dict(comparison_report=dict(experiment()["comparison_report"], status="incomplete")),
                     dict(comparison_report=dict(experiment()["comparison_report"], p95_duration_change_ms=0))]:
            newest = dict(experiment("new"), **edit)
            view = recommend.export(lambda _: {"experiments": [newest, experiment()]}, "spill")
            self.assertIsNone(recommend.suggest(view, "r1", "r2", "latency", "draft-1"))

    def test_input_and_scope(self):
        for item in [dict(experiment(), problem_id="other"), dict(experiment(), candidate_revision="NO_ECHO\n!"),
                     dict(experiment(), comparison_report=dict(experiment()["comparison_report"], wins="NO_ECHO"))]:
            with self.assertRaises(ValueError):
                recommend.export(lambda _: {"experiments": [item]}, "spill")
        with self.assertRaises(ValueError):
            recommend.export(lambda _: {"experiments": [experiment()], "next_before": "again"}, "spill")

    def test_kv_diagnostics_cannot_qualify(self):
        e = experiment()
        del e["comparison_report"], e["comparison"]
        e.update(source="kv_replay", decision="held", kv=dict(groups=[
            dict(stage="primary", driver="native", valid_rounds=4, late=None, trials=[
                dict(build="A", profile="prefix", switches=79, trace="NO_ECHO"),
                dict(build="B", profile="prefix", switches=32)])]))
        view = recommend.export(lambda _: {"experiments": [e]}, "spill")
        self.assertNotIn("NO_ECHO", json.dumps(view))
        self.assertEqual(view["experiments"][0]["groups"][0]["prefix_switches"], [79, 32])
        self.assertIsNone(recommend.suggest(view, "r1", "r2", "latency", "draft-1"))
