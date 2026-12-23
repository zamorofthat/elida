import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import compare_revisions as c
import import_experiment as importer


def archive(root):
    builds = {b: dict(revision=b.lower()*40, sha256=b.lower()*64) for b in "AB"}
    manifest = dict(builds=builds, kind="gpu", workload_sha256="e"*64)
    (root/"manifest.json").write_text(json.dumps(manifest))
    rows = [dict(session=i//20, turn=i%20, lane=i%32, replica="gpu-a", reason="load",
                 start_us=i, dispatch_us=1, upstream_us=2, prompt_tokens=100,
                 cached_prompt_tokens=60, ttft_ms=1, due_ns=i, ready_ns=i,
                 wake_ns=i, send_ns=i, first_text_ns=i, done_ns=i) for i in range(640)]
    trace = dict(requests=rows, iterations=[], private="NO_ECHO")
    for stage, rate in (("primary", None), ("preflight", 160), ("fixed", 160)):
        folder = root/stage
        folder.mkdir()
        order = c.matrix(stage, rate)
        trials = []
        for spec in order:
            name = "{driver}-{round}-{build}-{profile}.json".format(**spec)
            late = stage == "fixed" and spec["round"] == 1 and spec["driver"] == "aiperf"
            rows[0]["send_ns"] = 6000000 if late else 0
            (folder/name).write_text(json.dumps(trace))
            trials.append(dict(**spec, trace=name, trace_sha256=c.build.sha(folder/name),
                               workload_sha256=manifest["workload_sha256"],
                               binary_sha256=builds[spec["build"]]["sha256"],
                               controls={k: [0, 4, 0, 4] for k in c.lab.REPLICAS},
                               clock_origin="barrier" if spec["driver"] == "native" else "first_send",
                               late=int(late) if rate else None, max_lag_ms=6 if late else 0, rps=160,
                               **c.lab.kv.summarize(rows), **c.trace_stats(trace)))
        data = dict(manifest=manifest, stage=stage, order=order, kind="gpu", host="NO_ECHO",
                    rate=rate, tolerance_ms=5, trials=trials, comparison=c.compare(trials),
                    status="schedule missed" if stage == "fixed" else "complete")
        (folder/"comparison.json").write_text(json.dumps(data))
    return dict(experiment_id="try1", problem_id="switches", baseline_revision="a"*40,
                candidate_revision="b"*40, decision="held", change="Reserve capacity",
                reason="Timing missed", hypothesis="Load causes switches",
                expected_effect="Fewer switches", selection_criteria="Check every round",
                evidence_sha256=checksums(root))


def checksums(root):
    index = root/"SHA256SUMS"
    index.write_text("".join(f"{c.build.sha(p)}  ./{p.relative_to(root)}\n"
                             for p in sorted(root.rglob("*.json"))))
    return hashlib.sha256(index.read_bytes()).hexdigest()


class Imports(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.root = Path(tmp.name)
        cls.review = archive(cls.root)

    def test_incomplete_and_private(self):
        report = importer.import_report(self.root, self.review)
        body = json.dumps(report, allow_nan=False)
        self.assertLess(len(body), 32768)
        for private in ["NO_ECHO", "trace", "controls", "host", "execution_id", "score"]:
            self.assertNotIn(private, body)
        groups = report["kv"]["groups"]
        self.assertEqual(len(groups), 5)
        self.assertEqual(sum(len(g["trials"]) for g in groups), 56)
        self.assertEqual((groups[-1]["valid_rounds"], groups[-1]["late"]), (3, 4))
        self.assertIsNone(groups[0]["late"])
        self.assertEqual(groups[0]["trials"][0]["uncached_tokens"], 25600)

    def test_reviews_are_bound_to_the_evidence(self):
        for change in [dict(evidence_sha256="0"*64), dict(candidate_revision="c"*40),
                       dict(decision="accepted"), dict(prompt="NO_ECHO"),
                       dict(reason={"private": "NO_ECHO"}), dict(reason="private\ntranscript")]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                importer.import_report(self.root, {**self.review, **change})

    def test_linked_trace_is_never_read(self):
        trace = self.root/"primary"/"native-1-A-prefix.json"
        with tempfile.TemporaryDirectory() as d:
            copy = Path(d)/"original"
            copy.write_bytes(trace.read_bytes())
            try:
                trace.unlink()
                trace.symlink_to(copy)
                with self.assertRaises(ValueError):
                    importer.import_report(self.root, self.review)
            finally:
                trace.unlink(missing_ok=True)
                trace.write_bytes(copy.read_bytes())

    def test_rejects_invalid_trials_and_files(self):
        path = self.root/"fixed"/"comparison.json"
        original = path.read_bytes()
        try:
            for field, value in [("p50_ms", 5), ("late", 1), ("controls", {}), ("trace", "../private"),
                                 ("binary_sha256", "f"*64), ("trace_sha256", "1"*64)]:
                data = json.loads(original)
                data["trials"][0][field] = value
                path.write_text(json.dumps(data))
                with self.subTest(field=field), self.assertRaises(ValueError):
                    importer.import_report(self.root, {**self.review, "evidence_sha256": checksums(self.root)})
            path.write_bytes(original)
            checksums(self.root)
            path.write_bytes(original+b" ")
            with self.assertRaises(ValueError):
                importer.import_report(self.root, self.review)
        finally:
            path.write_bytes(original)
            checksums(self.root)

    def test_changed_prompt_counts_with_matching_totals(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            review=archive(root)
            path=root/"primary"/"comparison.json"
            data=json.loads(path.read_bytes())
            trial=data["trials"][0]
            trace=path.parent/trial["trace"]
            raw=json.loads(trace.read_bytes())
            raw["requests"][0]["prompt_tokens"]+=1
            raw["requests"][1]["prompt_tokens"]-=1
            trace.write_text(json.dumps(raw))
            trial["trace_sha256"]=c.build.sha(trace)
            path.write_text(json.dumps(data))
            review["evidence_sha256"]=checksums(root)
            with self.assertRaisesRegex(ValueError,"prompt counts"):
                importer.import_report(root, review)
