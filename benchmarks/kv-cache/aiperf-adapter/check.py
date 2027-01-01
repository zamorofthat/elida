"""Local, unscored integration check. Run from benchmarks/kv-cache."""
import collections
import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace

import aiperf_replay
import diagnostics
import lab
import pair_build

ap = Path(os.environ["AP"]).resolve()
if not __debug__:
    raise RuntimeError("Run with assertions enabled")
pair_build.check_adapter(ap, pair_build.AIPERF_VERSION)
args = SimpleNamespace(smoke=True, bin_dir=ap)
workload = lab.agents(32, 4)
plan = diagnostics.schedule(workload, 32, 200)
expected = {(i, turn): due for lane in plan for due, i, turn in lane}
os.environ["no_proxy"] = "127.0.0.1,localhost"


def replay(endpoints, mode, targets):
    with tempfile.TemporaryDirectory(dir=ap) as temp:
        folder = Path(temp)
        config = "prefix" if not targets else "baseline"
        with (folder / "proxy.log").open("wb") as stdout, lab.gateway(
                args, endpoints, config, output=stdout) as (url, api, env):
            lab.verify(url, env)
            (rows,), _ = aiperf_replay.replay(url, env, workload, plan, targets, closed=mode == "closed")
        records = [json.loads(line[9:]) for line in (folder / "proxy.log").read_text().splitlines()
                   if line.startswith("KV_TRACE ")]
        for row in rows:
            messages = workload[row["session"]][row["turn"]]["messages"]
            assert row["prompt_tokens"] == sum(len(msg.get("content", "").split()) for msg in messages)
        joined = diagnostics.join(rows, records)
        actual = {(r["session"],r["turn"]):r["replica"] for r in joined}
        assert not targets or actual == targets
        assert all((r["reason"] == "explicit") == bool(targets) for r in joined)
        error = max(abs(r["lag_ms"]) for r in rows)
        events = [(row["start_us"] + row[key], change) for row in joined
                  for key, change in [("dispatch_us", 1), ("end_us", -1)]]
        active = peak = 0
        for _, change in sorted(events):
            active += change
            peak = max(peak, active)
        result = dict(peak_inflight=peak, mode=mode, requests=len(joined), destinations=collections.Counter(actual.values()),
                      sessions=len(set(r["session"] for r in rows)), ttft_records=sum(r["ttft_ms"]>0 for r in rows),
                      cached_tokens=sum(r["cached_prompt_tokens"] for r in rows), max_relative_send_error_ms=None if mode=="closed" else round(error,2),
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

    args.tolerance_ms = 20
    workload = lab.agents(32, 20)
    plan = diagnostics.schedule(workload, 32, 200)
    with tempfile.TemporaryDirectory(dir=ap) as temp:
        for mode in ("baseline", "prefix", "forced"):
            assigned = actual if mode == "forced" else diagnostics.targets(plan, mode)
            path = Path(temp) / f"{mode}.json"
            summary, actual = diagnostics.trial(args, endpoints, workload, plan, mode, assigned,
                                                path, False, driver=aiperf_replay.replay)
            for row in json.loads(path.read_text())["requests"]:
                messages = workload[row["session"]][row["turn"]]["messages"]
                assert row["prompt_tokens"] == sum(len(m.get("content", "").split()) for m in messages)
            assert mode == "prefix" or assigned == actual
            runs.append(summary)
print(json.dumps(runs, indent=2))
raise SystemExit(int(any(r.get("late") for r in runs)))
