"""Paired KV diagnostics. These comparisons never qualify a release."""
import collections
import json
import statistics


def matrix(stage, rate):
    if stage not in ("primary", "preflight", "fixed") or (
            rate is not None if stage == "primary" else rate not in (120, 160)):
        raise ValueError("invalid stage or rate")
    order = ["AB", "BA", "BA", "AB"]
    profiles = ["baseline", "prefix"]
    return [dict(stage=stage, driver=driver, pacing="fixed" if rate else "closed",
                 rate=rate, round=n, build=build, profile=profile)
            for driver in (["native", "aiperf"] if rate else ["native"])
            for n, builds in enumerate(order[:1] if stage == "preflight" else order, 1)
            for build in builds
            for profile in (profiles if n % 2 else profiles[::-1])]


def trace_stats(trace):
    rows = trace["requests"]
    dispatches = collections.defaultdict(list)
    previous = {}
    switches = 0
    reasons = collections.Counter()
    for r in sorted(rows, key=lambda r: (r["session"], r["turn"])):
        gpu = r["replica"]
        dispatches[gpu].append(r["start_us"] + r["dispatch_us"])
        switches += previous.get(r["session"], gpu) != gpu
        previous[r["session"]] = gpu
        reasons[r["reason"]] += 1
    gaps = []
    for starts in dispatches.values():
        starts.sort()
        gaps.extend(b-a for a, b in zip(starts, starts[1:]))
    groups = [b["context"] for b in trace["iterations"]]
    return dict(gap_us=statistics.median(gaps) if gaps else None,
                upstream_us=statistics.median(r["upstream_us"] for r in rows),
                context_mean=sum(n*n for n in groups)/sum(groups) if sum(groups) else None,
                prompt_tokens=sum(r["prompt_tokens"] for r in rows),
                cached_tokens=sum(r["cached_prompt_tokens"] for r in rows),
                switches=switches, spills=reasons["spill"], reasons=dict(reasons))


METRICS = ("p50_ms", "p95_ms", "rps", "uncached_tokens", "gap_us", "upstream_us", "context_mean",
           "token_hit_ratio", "spills", "switches")


def compare(rows):
    if not rows:
        return {}
    stage, rate = rows[0]["stage"], rows[0]["rate"]
    expected = matrix(stage, rate)
    keys = tuple(expected[0])
    remaining = {tuple(r[k] for k in keys) for r in expected}
    index, binaries = {}, {}
    for row in rows:
        key = tuple(row[k] for k in keys)
        build = row["build"]
        if (key not in remaining or row["requests"] != 640 or
                row["workload_sha256"] != rows[0]["workload_sha256"] or
                binaries.setdefault(build, row["binary_sha256"]) != row["binary_sha256"] or
                (row["late"] is None) != (rate is None)):
            raise ValueError("duplicate, unexpected or inconsistent trial")
        remaining.remove(key)
        index[row["driver"], row["round"], build, row["profile"]] = row
    if len(set(binaries.values())) != len(binaries):
        raise ValueError("identical comparison binaries")
    result = {}
    for driver in dict.fromkeys(r["driver"] for r in expected):
        rounds = []
        for n in range(1, 2 if stage == "preflight" else 5):
            excluded, changes = [], {}
            for build in "AB":
                pair = {}
                for profile in ("baseline", "prefix"):
                    row = index.get((driver, n, build, profile))
                    if not row or row["late"]:
                        reason = "missing" if not row else "late"
                        excluded.append(f"{build} {profile} {reason}")
                    else:
                        pair[profile] = row
                if len(pair) == 2 and stage != "preflight":
                    for metric in METRICS:
                        a, b = pair["baseline"].get(metric), pair["prefix"].get(metric)
                        changes.setdefault(metric, {})[build] = 100*(b/a-1) if a and b is not None else None
            for values in changes.values():
                if len(values) == 2 and None not in values.values():
                    values["B-A"] = values["B"] - values["A"]
            rounds.append(dict(round=n, excluded=excluded, changes=changes))
        valid = sum(not r["excluded"] for r in rounds)
        median = {}
        if valid == 4:
            for metric in METRICS:
                changes = [r["changes"][metric] for r in rounds]
                median[metric] = ({k: statistics.median(v[k] for v in changes) for k in ("A", "B", "B-A")}
                                  if all("B-A" in v for v in changes) else None)
        result[driver] = dict(status="complete" if valid == len(rounds) else "incomplete",
                              valid=valid, rounds=rounds, median=median)
    return result


def display(value):
    return "—" if value is None else f"{value:.4g}"


def report(folder, data):
    rows = data["trials"]
    data["comparison"] = compare(rows)
    lines = ["# Matched KV diagnostic · unscored", "",
             f'{data["stage"]} · {data["kind"]} · {data["status"]} · {data["rate"] or "response paced"}', "",
             "| Trace | p50 ms | p95 ms | req/s | Timed | Usage | Uncached | Reuse | Spills | Switches | "
             "Median gap µs | Upstream µs | Mean context | Late |",
             "|---|" + "---:|"*13]
    for row in rows:
        values = [row[k] for k in ("p50_ms", "p95_ms", "rps", "timed", "reported", "uncached_tokens",
                                    "token_hit_ratio", "spills", "switches", "gap_us", "upstream_us",
                                    "context_mean", "late")]
        lines.append(f'| {row["trace"]} | ' + " | ".join(map(display, values)) + " |")
    lines += ["", "| Trace | Replica | Requests | Peak | Queue ms | Prefill ms |",
              "|---|---|---:|---:|---:|---:|"]
    for row in rows:
        for gpu, r in row["replicas"].items():
            values = [r[k] for k in ("requests", "peak_inflight", "request_queue_time_mean_ms",
                                     "request_prefill_time_mean_ms")]
            lines.append(f'| {row["trace"]} | {gpu} | ' + " | ".join(map(display, values)) + " |")
    for driver, group in data["comparison"].items():
        lines += ["", f'## {driver} · {group["valid"]} complete rounds · {group["status"]}', ""]
        for r in group["rounds"]:
            if r["excluded"]:
                lines.append(f'* Round {r["round"]} excluded for ' + ", ".join(r["excluded"]))
        if data["stage"] == "preflight":
            continue
        lines += ["", "Prefix relative to round-robin. Differences are paired percentage points.", "",
                  "| Round | Metric | A % | B % | B minus A |", "|---|---|---:|---:|---:|"]
        for r in group["rounds"] + [dict(round="Median", changes=group["median"])]:
            for metric, changes in r["changes"].items():
                vals = [display((changes or {}).get(k)) for k in ("A", "B", "B-A")]
                lines.append(f'| {r["round"]} | {metric} | ' + " | ".join(vals) + " |")
    for name, content in [("comparison.json", json.dumps(data, indent=2, allow_nan=False)),
                          ("comparison.md", "\n".join(lines))]:
        tmp = folder / (name + ".tmp")
        tmp.write_text(content + "\n")
        tmp.replace(folder / name)
