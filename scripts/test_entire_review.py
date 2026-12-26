import contextlib
import io
import unittest
from unittest.mock import patch

import entire_review


class EntireReviewTest(unittest.TestCase):
    def setUp(self):
        self.pr = dict(headRefName="fix/kv", baseRefName="staging", headRefOid="a" * 40,
                       isCrossRepository=False)
        self.change = dict(id="change", current=True, branch="fix/kv", base="staging",
                           mergeability={"head_sha": self.pr["headRefOid"]})
        self.trail = dict(id="trail", changes=[self.change])
        self.runs = [dict(id=name + "-1", change_id="change", agent={"name": name}, status="succeeded",
                          head_sha=self.pr["headRefOid"]) for name in ("Code review", "Slop")]
        self.report = dict(trail=dict(id="trail", url="https://entire.com/example"),
                           counts=dict(Open=0), findings=[], has_more=False)

    def check(self, *pages, final_pr=None, final_runs=None):
        pages = pages or (dict(items=self.runs),)
        run_pages = iter([*pages, dict(items=self.runs if final_runs is None else final_runs)])
        prs = iter([self.pr, final_pr or self.pr])

        def reply(*args):
            if args[0] == "gh":
                return next(prs)
            if args[1] == "project":
                return next(run_pages)
            if args[2] == "show":
                return self.trail
            if isinstance(self.report, Exception):
                raise self.report
            return self.report

        output = io.StringIO()
        with patch.object(entire_review, "read_json", side_effect=reply) as read, \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
            result = entire_review.main(348)
        if not self.pr["isCrossRepository"]:
            self.assertIn("--branch", read.call_args_list[1].args)
            self.assertIn("fix/kv", read.call_args_list[1].args)
        return result, output.getvalue()

    def test_clean_after_both_agents_finish_across_pages(self):
        result, output = self.check(dict(items=self.runs[:1], next_cursor="next"),
                                    dict(items=self.runs[1:]))
        self.assertEqual(result, 0, output)
        self.assertIn(self.pr["headRefOid"], output)
        self.assertIn("https://entire.com/example", output)

    def test_any_open_finding_blocks_even_with_successful_runs(self):
        for severity in ("low", "medium", "high"):
            with self.subTest(severity=severity):
                self.report.update(counts=dict(Open=1), findings=[dict(
                    severity=severity, body="Check the scope", location=dict(
                        filePath="stream_usage.go", startLine=102))])
                result, output = self.check()
                self.assertNotEqual(result, 0)
                self.assertIn(severity, output.lower())
                self.assertIn("stream_usage.go:102", output)
                self.assertIn("Check the scope", output)

    def test_newest_run_wins_and_must_match_change_and_commit(self):
        for status in ("queued", "running", "failed", "timed_out", "canceled"):
            with self.subTest(status=status):
                newer = dict(self.runs[1], status=status)
                self.assertNotEqual(self.check(dict(items=[newer, *self.runs]))[0], 0)
        for mismatch in (dict(head_sha="old"), dict(change_id="other")):
            wrong = dict(self.runs[1], **mismatch)
            self.assertNotEqual(self.check(dict(items=[self.runs[0], wrong]))[0], 0)

    def test_retry_during_findings_lookup_invalidates_the_result(self):
        for status in ("queued", "succeeded"):
            with self.subTest(status=status):
                retry = dict(self.runs[1], id="Slop-2", status=status)
                result, output = self.check(final_runs=[retry, *self.runs])
                self.assertNotEqual(result, 0, output)
                self.assertIn("review runs changed", output)

    def test_incomplete_unavailable_or_unrelated_findings_block(self):
        for report in (dict(self.report, has_more=True), dict(self.report, counts=dict(Open=1)),
                       dict(self.report, trail=dict(id="other")), {}, OSError("CLI unavailable")):
            with self.subTest(report=report):
                self.report = report
                self.assertNotEqual(self.check()[0], 0)

    def test_cannot_reuse_a_review_from_another_branch_or_fork(self):
        for change in (dict(self.change, branch="other"), dict(self.change, base="main"),
                       dict(self.change, mergeability=None), dict(self.change, current=False)):
            with self.subTest(change=change):
                self.trail["changes"] = [change]
                self.assertNotEqual(self.check()[0], 0)
        self.trail["changes"] = [self.change]
        self.pr["isCrossRepository"] = True
        self.assertNotEqual(self.check()[0], 0)

    def test_stale_trail_or_push_during_review_blocks(self):
        self.assertNotEqual(self.check(final_pr=dict(self.pr, headRefOid="b" * 40))[0], 0)
        self.change["mergeability"]["head_sha"] = "old"
        self.assertNotEqual(self.check()[0], 0)
