"""Paired KV diagnostics. These comparisons never qualify a release."""
import argparse
import collections
import hashlib
import json
import os
from pathlib import Path
import platform
import secrets
import signal
import statistics
import subprocess
import time

import aiperf_replay
import diagnostics as d
import lab
import pair_build as build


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


def check_coverage(row):
    if (row["requests"] != 640 or row["reported"] != 640 or row["timed"] != 640
            or set(row["controls"]) != set(lab.REPLICAS)
            or any(lab.kv.verdict(v) != "pass" for v in row["controls"].values())):
        raise ValueError("incomplete coverage or isolation failure")


def require_preflight(data, rate, host, manifest):
    tolerance = 20 if manifest["kind"] == "smoke" else 5
    if (data["kind"] != manifest["kind"] or data["tolerance_ms"] != tolerance
            or data["stage"] != "preflight" or data["status"] != "complete" or data["rate"] != rate
            or data["host"] != host or data["manifest"] != manifest or len(data["trials"]) != 8
            or any(g["status"] != "complete" for g in compare(data["trials"]).values())):
        raise ValueError("need a passing preflight at the same rate on this host with these inputs")
    for row in data["trials"]:
        check_coverage(row)
        origin = "first_send" if row["driver"] == "aiperf" else "barrier"
        if (row["clock_origin"] != origin or not 0 <= row["max_lag_ms"] <= tolerance
                or row["stage"] != "preflight" or row["rate"] != rate or
                row["binary_sha256"] != manifest["builds"][row["build"]]["sha256"] or
                row["workload_sha256"] != manifest["workload_sha256"]):
            raise ValueError("preflight manifest mismatch")


def check_stack(endpoints, smoke):
    if not all(endpoints.get(k) for k in ("A", "B")) or endpoints["A"] == endpoints["B"]:
        raise ValueError("two replicas required")
    if smoke:
        return
    ids = endpoints["containers"]
    if set(ids) != set(lab.REPLICAS) or len(set(ids.values())) != 2:
        raise ValueError("missing GPU replica")
    for container in ids.values():
        status = subprocess.check_output(["docker", "inspect", "--format",
            "{{.State.Health.Status}} {{.Config.Image}} {{json .Config.Cmd}}", container], text=True)
        health, image, command = status.split(" ", 2)
        cmd = json.loads(command)
        if (health != "healthy" or image != build.IMAGE or cmd[cmd.index("--model")+1] != build.MODEL
                or cmd[cmd.index("--revision")+1] != build.SNAPSHOT):
            raise ValueError("GPU stack changed")


def execute(args, manifest, folder, host):
    schedule = matrix(args.stage, args.rate)
    sessions = lab.agents(32, 20)
    plan = d.schedule(sessions, 32, 32000/args.rate if args.rate else 200)
    args.bin_dir = args.manifest.parent
    args.tolerance_ms = 20 if args.smoke else 5
    args.pinned_image, args.snapshot = build.IMAGE, build.SNAPSHOT
    folder.mkdir(mode=0o700, parents=True)
    print(folder, flush=True)
    data = dict(manifest=manifest, host=host, stage=args.stage, kind=manifest["kind"],
                rate=args.rate, tolerance_ms=args.tolerance_ms, status="incomplete",
                order=schedule, trials=[])
    report(folder, data)
    prompts = None
    with lab.replicas(args, diagnostic=True) as (endpoints, _):
        for spec in schedule:
            check_stack(endpoints, args.smoke)
            label, profile = spec["build"], spec["profile"]
            args.bin_dir = args.manifest.parent / label
            binary = manifest["builds"][label]["sha256"]
            if build.sha(args.bin_dir/"elida") != binary:
                raise ValueError("binary changed during stage")
            mode = profile if args.rate else "closed-"+profile
            path = folder / "{driver}-{round}-{build}-{profile}.json".format(**spec)
            print(path.name, flush=True)
            driver = aiperf_replay.replay if spec["driver"] == "aiperf" else None
            summary, _ = d.trial(args, endpoints, sessions, plan, mode, d.targets(plan, profile),
                                 path, False, driver=driver)
            check_stack(endpoints, args.smoke)
            check_coverage(summary)
            trace = json.loads(path.read_text())
            counts = {(r["session"], r["turn"]): r["prompt_tokens"] for r in trace["requests"]}
            if len(counts) != 640 or (prompts is not None and prompts != counts):
                raise ValueError("per-turn prompt counts changed")
            prompts = counts
            data["trials"].append(dict(**spec, **summary, **trace_stats(trace), binary_sha256=binary,
                                       workload_sha256=manifest["workload_sha256"], trace_sha256=build.sha(path)))
            report(folder, data)
    passed = all(group["status"] == "complete" for group in data["comparison"].values())
    data["status"] = "complete" if passed else "schedule missed"
    report(folder, data)
    return int(not passed)


def run(args):
    matrix(args.stage, args.rate)
    folder = args.manifest.parent
    manifest = json.loads(args.manifest.read_text())
    build.check_binaries(folder, manifest["builds"])
    machine = platform.machine().lower().replace("x86_64", "amd64").replace("aarch64", "arm64")
    target = platform.system().lower()+"/"+machine
    if (manifest["target"] != target or any(manifest[k] != v for k, v in build.inputs(args.smoke).items())
            or (args.smoke and manifest["fixture_sha256"] != build.sha(folder/"fixture"))):
        raise ValueError("manifest mismatch")
    ap = Path(os.environ["AP"]).resolve()
    build.check_adapter(ap, manifest["aiperf"])
    identity = [platform.node(), platform.platform()]
    if not args.smoke:
        if target != "linux/amd64" or os.environ.get("LAB_MODEL", build.MODEL) != build.MODEL:
            raise ValueError("expected Linux amd64 and pinned model")
        inventory = subprocess.check_output(["nvidia-smi", "--query-gpu=uuid,name,memory.total,driver_version",
                                             "--format=csv,noheader,nounits"], text=True).splitlines()
        if len(inventory) != 2 or any("H100" not in r or not 78000 <= int(r.split(",")[2]) <= 83000
                                      for r in inventory):
            raise ValueError("expected two H100 80 GB GPUs")
        identity.extend(inventory)
    host = hashlib.sha256(json.dumps(identity).encode()).hexdigest()
    if args.stage == "fixed":
        if not args.preflight:
            raise ValueError("missing preflight")
        require_preflight(json.loads(args.preflight.read_text()), args.rate, host, manifest)
    elif args.preflight:
        raise ValueError("only fixed accepts --preflight")
    stamp = time.strftime("%Y%m%d-%H%M%S-") + args.stage + "-" + secrets.token_hex(3)
    os.environ["no_proxy"] = "127.0.0.1,localhost"
    return execute(args, manifest, folder / stamp, host)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    parser = argparse.ArgumentParser(description=__doc__)
    kind = parser.add_mutually_exclusive_group(required=True)
    kind.add_argument("--smoke", action="store_true")
    kind.add_argument("--gpu", action="store_true")
    parser.add_argument("--manifest", required=True, type=lambda p: Path(p).resolve())
    parser.add_argument("--stage", required=True, choices=["primary", "preflight", "fixed"])
    parser.add_argument("--rate", type=int, choices=[160, 120])
    parser.add_argument("--preflight", type=Path)
    raise SystemExit(run(parser.parse_args()))
