import unittest

import compare_revisions as c


def synthetic(stage="primary", rate=None):
    return [dict(r, binary_sha256=r["build"], workload_sha256="same", requests=640,
                 late=0 if rate else None, p50_ms=100 if r["profile"] == "baseline"
                 else (90 if r["build"] == "A" else 80)) for r in c.matrix(stage, rate)]


class Comparisons(unittest.TestCase):
    def test_order_and_direction(self):
        rows = synthetic()
        self.assertEqual(len(rows), 16)
        self.assertEqual([r["build"] for r in rows[::2]], list("ABBABAAB"))
        self.assertEqual([r["profile"] for r in rows[4:6]], ["prefix", "baseline"])
        self.assertEqual(len(synthetic("preflight", 160)), 8)
        self.assertEqual(len(synthetic("fixed", 160)), 32)
        result = c.compare(rows)["native"]
        self.assertAlmostEqual(result["median"]["p50_ms"]["B-A"], -10)
        self.assertEqual(c.compare(rows[:-1])["native"]["status"], "incomplete")
        rows[0]["p50_ms"] = 0
        self.assertIsNone(c.compare(rows)["native"]["median"]["p50_ms"])

    def test_invalid_pairs(self):
        for change in [dict(driver="aiperf"), dict(workload_sha256="other"),
                       dict(binary_sha256="other"), dict(requests=639)]:
            rows = synthetic()
            rows[0].update(change)
            with self.assertRaises(ValueError):
                c.compare(rows)
        rows = synthetic()
        with self.assertRaises(ValueError):
            c.compare(rows + rows[:1])
        rows = synthetic("fixed", 160)
        rows[0]["late"] = 1
        result = c.compare(rows)
        self.assertEqual(result["native"]["valid"], 3)
        self.assertEqual(result["native"]["status"], "incomplete")
        self.assertEqual(result["aiperf"]["valid"], 4)
        self.assertFalse(result["native"]["median"])

    def test_pooled_gaps_and_context(self):
        rows = [dict(session=0, turn=i, reason="load" if i == 0 else "spill",
                     replica=g, start_us=t, dispatch_us=i, upstream_us=10, prompt_tokens=12,
                     cached_prompt_tokens=1)
                for i, (g, t) in enumerate([("a", 100), ("b", 110), ("a", 140)])]
        stats = c.trace_stats(dict(requests=rows, iterations=[{"context": 1}, {"context": 3}]))
        self.assertEqual(stats["gap_us"], 42)
        self.assertEqual(stats["context_mean"], 2.5)
        self.assertEqual(stats["switches"], 2)
        self.assertEqual(stats["spills"], 2)
        self.assertEqual(stats["prompt_tokens"], 36)


class Runner(unittest.TestCase):
    def setUp(self):
        import tempfile
        from pathlib import Path
        from types import SimpleNamespace
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.folder = Path(self.temp.name)
        self.args = SimpleNamespace(stage="primary", rate=None, smoke=True, preflight=None,
                                    manifest=self.folder/"manifest.json")
        self.manifest = {"kind": "smoke", "builds": {}, "workload_sha256": "w"}
        for label, rev in c.build.REVISIONS.items():
            path = self.folder / label / "elida"
            path.parent.mkdir()
            path.write_text(c.build.marker(label))
            self.manifest["builds"][label] = {"revision": rev, "path": label+"/elida",
                                               "sha256": c.build.sha(path)}

    def test_swap_rejected_before_launch(self):
        import json
        from unittest.mock import patch
        self.manifest["builds"]["A"]["path"] = "B/elida"
        self.args.manifest.write_text(json.dumps(self.manifest))
        with patch.object(c.lab, "replicas") as stack, self.assertRaises(ValueError):
            c.run(self.args)
        stack.assert_not_called()
        with self.assertRaises(ValueError):
            c.build.check_binaries(self.folder, self.manifest["builds"])

    def test_failed_or_interrupted_trial(self):
        import json
        from unittest.mock import patch
        for n, error in enumerate([RuntimeError("tenant failed KV_KEY_A"), KeyboardInterrupt()]):
            folder = self.folder / str(n)
            with (patch.object(c.lab, "replicas") as stack, patch.object(c.d, "trial", side_effect=error),
                  self.assertRaises(type(error))):
                stack.return_value.__enter__.return_value = ({"A": 1, "B": 2}, None)
                c.execute(self.args, self.manifest, folder, "host")
            stack.return_value.__exit__.assert_called_once()
            raw = (folder/"comparison.json").read_text()
            self.assertEqual(json.loads(raw)["status"], "incomplete")
            self.assertNotIn("KV_KEY_A", raw)
            self.assertEqual(folder.stat().st_mode & 0o077, 0)

    def test_lost_replica(self):
        from unittest.mock import patch
        with (patch.object(c.lab, "replicas") as stack, patch.object(c.d, "trial") as trial,
              self.assertRaises(ValueError)):
            stack.return_value.__enter__.return_value = ({"A": 1}, None)
            c.execute(self.args, self.manifest, self.folder/"results", "host")
        trial.assert_not_called()

    def test_preflight_must_match(self):
        from copy import deepcopy
        data = dict(stage="preflight", rate=160, host="here", manifest=self.manifest,
                    kind="smoke", tolerance_ms=20, status="complete", trials=synthetic("preflight", 160))
        for row in data["trials"]:
            row.update(binary_sha256=self.manifest["builds"][row["build"]]["sha256"],
                       workload_sha256="w", timed=640, reported=640, max_lag_ms=2,
                       clock_origin="barrier" if row["driver"] == "native" else "first_send",
                       controls={gpu: [0, 1, 0, 1] for gpu in c.lab.REPLICAS})
        c.require_preflight(data, 160, "here", self.manifest)
        for change in [dict(rate=120), dict(host="other"), dict(manifest={}), dict(kind="gpu"),
                       dict(tolerance_ms=25), dict(status="incomplete"), dict(trials=data["trials"][:-1])]:
            with self.subTest(field=list(change)), self.assertRaises(ValueError):
                c.require_preflight(dict(data, **change), 160, "here", self.manifest)
        for change in [dict(timed=639), dict(reported=639), dict(max_lag_ms=20.000001),
                       dict(controls={}), dict(controls={g: [0, 1, 1, 1] for g in c.lab.REPLICAS}),
                       dict(late=1), dict(clock_origin="first_send")]:
            bad = deepcopy(data)
            bad["trials"][0].update(change)
            with self.subTest(field=list(change)), self.assertRaises(ValueError):
                c.require_preflight(bad, 160, "here", self.manifest)

    def test_replay_lock_excludes_upstream_orjson(self):
        try:
            import tomllib
        except ModuleNotFoundError:
            self.skipTest("The optional replay environment requires Python 3.11+")

        project = c.build.ADAPTER.parent
        config = tomllib.loads((project / "pyproject.toml").read_text())
        lock = tomllib.loads((project / "uv.lock").read_text())
        self.assertIn("orjson", config["tool"]["uv"]["exclude-dependencies"])
        packages = {p["name"]: p["version"] for p in lock["package"]}
        self.assertNotIn("orjson", packages)
        self.assertIn("meteorjson", packages)
        self.assertIn("meteorjson-orjson", packages)
        self.assertEqual(packages["aiperf"], c.build.AIPERF_VERSION)

    def test_replay_rejects_unsafe_json(self):
        import shutil
        import subprocess
        import venv
        from pathlib import Path

        # Exercise the interpreter used by the driver without installing AIPerf.
        env = self.folder / "venv"
        venv.EnvBuilder(with_pip=False).create(env)
        site = Path(subprocess.check_output(
            [env / "bin/python", "-I", "-c", "import sysconfig; print(sysconfig.get_path('purelib'))"],
            text=True).strip())
        shutil.copytree(c.build.ADAPTER, site / "elida_replay")

        def package(name, version):
            info = site / f"{name}-{version}.dist-info"
            info.mkdir()
            (info / "METADATA").write_text(f"Name: {name}\nVersion: {version}\n")

        package("aiperf", "0.15.0")
        (site / "meteorjson.py").touch()
        shim = site / "orjson.py"
        alias = "import sys, meteorjson\nsys.modules[__name__] = meteorjson\n"
        shim.write_text(alias)
        c.build.check_adapter(self.folder, "0.15.0")

        shim.write_text("")
        with self.subTest("wrong module"), self.assertRaises(ValueError):
            c.build.check_adapter(self.folder, "0.15.0")
        shim.write_text(alias)
        package("orjson", "3.11.9")
        with self.subTest("shim masking an installed orjson"), self.assertRaises(ValueError):
            c.build.check_adapter(self.folder, "0.15.0")

    def test_installed_adapter_drift(self):
        import shutil
        from unittest.mock import patch
        adapter = self.folder / "elida_replay"
        shutil.copytree(c.lab.HERE/"aiperf-adapter"/"elida_replay", adapter)
        with patch.object(c.build.subprocess, "check_output", return_value=f"0.15.0\n{adapter}\n"):
            c.build.check_adapter(self.folder, "0.15.0")
            for file in ("loader.py", "plugins.yaml"):
                original = (adapter/file).read_bytes()
                (adapter/file).write_bytes(b"stale")
                with self.assertRaises(ValueError):
                    c.build.check_adapter(self.folder, "0.15.0")
                (adapter/file).write_bytes(original)
