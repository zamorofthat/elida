"""Shared AIPerf driver for the isolated, synthetic KV lab."""
import json
import math
import os
from pathlib import Path
import subprocess
import tempfile


def validate_export(entries, plan, assigned):
    expected = {(i, j): (lane, due) for lane, work in enumerate(plan) for due, i, j in work}
    rows = []
    for entry in entries:
        if entry.get("error"):
            raise ValueError("AIPerf request failed")
        try:
            meta, metrics = entry["metadata"], entry["metrics"]
            i, j = int(meta["conversation_id"].removeprefix("lab-")), meta["turn_index"]
            lane, due = expected.pop((i, j))
            n = metrics["usage_prompt_tokens"]["value"]
            c = metrics["usage_prompt_cache_read_tokens"]["value"]
            t = metrics["time_to_first_token"]
            start, end = meta["request_start_ns"], meta["request_end_ns"]
            if (meta["conversation_id"] != f"lab-{i}" or type(j) is not int or
                    any(type(x) is not int for x in (start, end)) or not 0 <= start < end or
                    t["unit"] != "ms" or not 0 < t["value"] < math.inf or
                    round(t["value"] * 1e6) > end - start or
                    any(not float(x).is_integer() for x in (n, c)) or not (n > 0 and 0 <= c <= n)):
                raise ValueError("invalid AIPerf identity, timing or token count")
        except (KeyError, TypeError, AttributeError) as exc:
            raise ValueError("malformed or duplicate AIPerf turn") from exc
        rows.append(dict(session=i, turn=j, backend=assigned.get((i, j)), lane=lane,
                         prompt_tokens=int(n), cached_prompt_tokens=int(c), ttft_ms=t["value"],
                         due_ms=due, due_ns=round(due*1e6), ready_ns=None, wake_ns=None,
                         prior_done_ns=None, prior_lag_ns=None, first_text_ns=None,
                         send_ns=start, done_ns=end))
    if expected or not rows:
        raise ValueError("missing AIPerf turns")
    origin = min(r["send_ns"] for r in rows)
    rows.sort(key=lambda r: (r["session"], r["turn"]))
    last = {}
    for row in rows:
        row["send_ns"] -= origin
        row["done_ns"] -= origin
        if row["send_ns"] < last.get(row["session"], 0):
            raise ValueError("overlapping AIPerf turns")
        last[row["session"]] = row["done_ns"]
        row["sent_ms"] = row["send_ns"] / 1e6
        row["lag_ms"] = (row["send_ns"] - row["due_ns"]) / 1e6
    return [rows], max(last.values()) / 1e9


def replay(url, env, sessions, plan, assigned, *, closed=False):
    ap = Path(os.environ["AP"]).resolve()
    expected = {(i, j): due for lane in plan for due, i, j in lane}
    with tempfile.TemporaryDirectory(dir=ap) as temp:
        folder = Path(temp)
        trace = folder / "input.jsonl"
        with trace.open("w") as out:
            for (i, j), due in sorted(expected.items(), key=lambda pair: pair[1]):
                body = sessions[i][j]
                item = dict(session_id=f"lab-{i}", timestamp=due, messages=body["messages"],
                            tools=body["tools"], assistant_responses="recorded")
                if assigned.get((i, j)):
                    item["extra"] = {"replica": assigned[i, j]}
                print(json.dumps(item), file=out)
        command = [ap / "venv/bin/python", "-I", "-m", "aiperf", "profile", "--url", url, "--model", "lab-model",
                   "--tokenizer", "builtin", "--input-file", trace, "--custom-dataset-type",
                   "elida_trace", "--endpoint-type", "chat", "--streaming", "--no-gpu-telemetry",
                   "--no-server-metrics", "--ui-type", "simple", "--workers-max", "8",
                   "--api-key", env["KV_KEY_A"]]
        if closed:
            command.extend(["--no-fixed-schedule", "--ignore-trace-delays", "--concurrency",
                            str(len(plan)), "--num-conversations", str(len(sessions))])
        else:
            command.append("--fixed-schedule")
        local = dict(PATH=str(ap / "venv/bin") + ":/usr/bin:/bin:/usr/sbin:/sbin", HOME=temp,
                     NO_PROXY="localhost,127.0.0.1", HF_HUB_OFFLINE="1",
                     HF_HUB_DISABLE_TELEMETRY="1", DO_NOT_TRACK="1")
        try:
            result = subprocess.run(command, cwd=folder, env=local, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.STDOUT, timeout=150 + max(expected.values()) / 1000)
        except subprocess.TimeoutExpired:
            raise RuntimeError("AIPerf timed out") from None
        if result.returncode:
            raise RuntimeError(f"AIPerf failed with exit {result.returncode}")
        path, = folder.glob("artifacts/*/profile_export.jsonl")
        return validate_export(map(json.loads, path.read_text().splitlines()), plan, assigned)
