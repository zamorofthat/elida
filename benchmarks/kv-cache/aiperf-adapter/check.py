"""Local, unscored integration check. Run from benchmarks/kv-cache."""
import collections
import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace

import diagnostics
import lab

ap = Path(os.environ["AP"]).resolve()
if not __debug__:
    raise RuntimeError("Run with assertions enabled")
args = SimpleNamespace(smoke=True, bin_dir=ap)
workload = lab.agents(32, 4)
plan = diagnostics.schedule(workload, 32, 200)
expected = {(i, turn): due for lane in plan for due, i, turn in lane}
os.environ["no_proxy"] = "127.0.0.1,localhost"


def replay(endpoints, mode, targets):
    with tempfile.TemporaryDirectory(dir=ap) as temp:
        folder = Path(temp)
        trace = folder / "input.jsonl"
        with trace.open("w") as out:
            for (i, j), due in sorted(expected.items(), key=lambda pair: pair[1]):
                item = dict(session_id=f"lab-{i}", timestamp=due, messages=workload[i][j]["messages"],
                            tools=workload[i][j]["tools"], assistant_responses="recorded")
                if targets:
                    item["extra"] = {"replica": targets[i, j]}
                print(json.dumps(item), file=out)
        config = "prefix" if not targets else "baseline"
        with (folder / "proxy.log").open("wb") as stdout, lab.gateway(
                args, endpoints, config, output=stdout) as (url, api, env):
            lab.verify(url, env)
            command = [ap / "venv/bin/aiperf", "profile", "--url", url, "--model", "lab-model",
                       "--tokenizer", "builtin", "--input-file", trace, "--custom-dataset-type",
                       "elida_trace", "--fixed-schedule", "--endpoint-type", "chat", "--streaming",
                       "--no-gpu-telemetry", "--no-server-metrics", "--ui-type", "simple", "--workers-max", "1", "--api-key", env["KV_KEY_A"]]
            if mode == "closed":
                command.remove("--fixed-schedule")
                command.extend(["--no-fixed-schedule","--ignore-trace-delays","--concurrency","32","--num-conversations","32"])
            local = dict(PATH=str(ap/"venv/bin")+":/usr/bin:/bin:/usr/sbin:/sbin", HOME=str(ap),
                         NO_PROXY="localhost,127.0.0.1",
                         HF_HUB_OFFLINE="1", HF_HUB_DISABLE_TELEMETRY="1", DO_NOT_TRACK="1")
            p = subprocess.run(command, cwd=folder, env=local, text=True, stdout=subprocess.PIPE,
                               stderr=subprocess.STDOUT, timeout=100)
            if p.returncode:
                raise RuntimeError("AIPerf did not complete")
        records = [json.loads(line[9:]) for line in (folder / "proxy.log").read_text().splitlines()
                   if line.startswith("KV_TRACE ")]
        path, = folder.glob("artifacts/*/profile_export.jsonl")
        rows = []
        for line in path.read_text().splitlines():
            entry = json.loads(line)
            assert not entry.get("error")
            meta, metrics = entry["metadata"], entry["metrics"]
            i, j = int(meta["conversation_id"].removeprefix("lab-")), meta["turn_index"]
            assert metrics["usage_prompt_tokens"]["value"] == sum(
                len(msg.get("content", "").split()) for msg in workload[i][j]["messages"])
            rows.append(dict(session=i, turn=j, backend=targets.get((i,j)), start_ns=meta["request_start_ns"],
                             ttft=metrics["time_to_first_token"]["value"],
                             cached=metrics["usage_prompt_cache_read_tokens"]["value"]))
        assert len(rows) == len(expected) and {(r["session"],r["turn"]) for r in rows} == set(expected)
        joined = diagnostics.join(rows, records)
        actual = {(r["session"],r["turn"]):r["replica"] for r in joined}
        assert not targets or actual == targets
        assert all((r["reason"] == "explicit") == bool(targets) for r in joined)
        first = min(r["start_ns"] for r in joined)
        error = max(abs((r["start_ns"] - first)/1e6 - expected[r["session"],r["turn"]]) for r in joined)
        events = [(row["start_us"] + row[key], change) for row in joined
                  for key, change in [("dispatch_us", 1), ("end_us", -1)]]
        active = peak = 0
        for _, change in sorted(events):
            active += change
            peak = max(peak, active)
        result = dict(peak_inflight=peak, mode=mode, requests=len(joined), destinations=collections.Counter(actual.values()),
                      sessions=len(set(r["session"] for r in rows)), ttft_records=sum(r["ttft"]>0 for r in rows),
                      cached_tokens=sum(r["cached"] for r in rows), max_relative_send_error_ms=None if mode=="closed" else round(error,2),
                      matched_targets=len(targets) if targets else None)
        assert result["ttft_records"] == len(expected)
        return actual, result


with lab.replicas(args) as (endpoints,_):
    runs=[]
    for mode, targets in [("closed", {}), ("prefix",{}), ("round-robin", diagnostics.targets(plan,"baseline"))]:
        actual, report = replay(endpoints,mode,targets)
        runs.append(report)
        if mode == "prefix":
            _, report = replay(endpoints,"forced",actual)
            runs.append(report)
print(json.dumps(runs, indent=2))
