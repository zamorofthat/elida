"""Diagnostic-only pacing experiment on one build, two replicas and three routing profiles."""
import argparse
import collections
import hashlib
import itertools
import json
import os
from pathlib import Path
import platform
import secrets
import signal
import statistics
import subprocess
import time

import compare_revisions as paired
import diagnostics as d
import lab
import pair_build as build

PROFILES = ("baseline", "prefix", "paced")
METRICS = ("p50_ms", "p95_ms", "rps", "uncached_tokens")


LOADS = (8, 16, 32)
CAP_US = 3500


def matrix():
    rounds = [(workers, profiles, False) for workers in LOADS
              for profiles in itertools.permutations(PROFILES)]
    rounds.append((32, PROFILES, True))
    return [dict(round=n, workers=workers, profile=profile, fixed=fixed)
            for n, (workers, profiles, fixed) in enumerate(rounds, 1) for profile in profiles]


def screen(changes):
    """Screen six paired percentage changes at one load. Never certify a build."""
    if len(changes) != 6 or any(not c or any(c.get(k) is None for k in METRICS) for c in changes):
        return None
    med = {k: statistics.median(c[k] for c in changes) for k in METRICS}
    meets = (med["p50_ms"] < 0 and med["p95_ms"] <= 0 and med["rps"] >= 10
             and med["uncached_tokens"] <= -30)
    return dict(median_pct=med, meets_targets=meets)


def pacing_stats(rows, enabled):
    orders = {}
    waits = []
    caps = delayed = queue_over = timer_over = 0
    for r in rows:
        fields = ("pace_entry_us", "pace_target_us", "pace_release_us", "pace_wait_ns", "pace_order",
                  "pace_active", "pace_head_us", "pace_arm_us", "pace_wake_us")
        if any(type(r.get(k)) is not int for k in fields):
            raise ValueError("missing diagnostic pacing evidence")
        entry, target, release, wait, order, active, head, arm, wake = (r[k] for k in fields)
        if not enabled:
            if any(r[k] for k in fields):
                raise ValueError("pacing leaked into control")
            continue
        if (not 0 <= entry <= target <= release <= r["dispatch_us"] or target-entry > CAP_US
                or wait < 0 or abs(wait-(release-entry)*1000) >= 1000 or order <= 0):
            raise ValueError("invalid pacing timeline")
        if (active < 0 or (active < 4 and target > entry) or not entry <= head <= release
                or (wake and not head <= arm <= target <= wake <= release)
                or (not wake and arm)):
            raise ValueError("invalid pressure or timer evidence")
        queue_over += head-entry > 5000
        timer_over += bool(wake and arm-entry <= 5000 < wake-entry)
        orders.setdefault(r["replica"], []).append(order)
        waits.append(wait)
        caps += target-entry == CAP_US
        delayed += target > entry
    for seq in orders.values():
        if sorted(seq) != list(range(1, len(seq)+1)):
            raise ValueError("missing or duplicate pacing release")
    return dict(mean_wait_ms=statistics.mean(waits)/1e6 if waits else 0,
                max_wait_ms=max(waits, default=0)/1e6, cap_hits=caps, delayed=delayed,
                queue_over_5ms=queue_over, timer_over_5ms=timer_over,
                overshoots=sum(w > 5000000 for w in waits))


def burst_count(rows):
    # Count follow-ups behind at least three live dispatches in 5 ms.
    active = collections.defaultdict(list)
    count = 0
    for row in sorted(rows, key=lambda r: r["start_us"] + r["dispatch_us"]):
        now = row["start_us"] + row["dispatch_us"]
        replica = row["replica"]
        live = [(t, end) for t, end in active[replica] if now-t < 5000 and end > now]
        if row["turn"] and len(live) >= 3:
            count += 1
        live.append((now, row["start_us"] + row["end_us"]))
        active[replica] = live
    return count


def change(paced, control):
    if not d.comparable(paced, control):
        return None
    return {k: 100*(paced[k]-control[k])/control[k] if control[k] else None for k in METRICS}


def report(folder, data):
    pairs = []
    lines = [f"# Pressure-gated KV pacing diagnostic · {data['kind']}", "", data["status"], "",
             "Client time to first text includes the wait. Times in milliseconds.", "",
             "| Trace | Workers | p50 | p95 | req/s | Uncached | Switches | Bursts | Gap | Context | Wait mean | Wait max | >5 ms | Late |",
             "|---|" + "---:|"*13]
    groups = {}
    for t in data["trials"]:
        groups.setdefault(t["round"], {})[t["profile"]] = t
        values = [t["workers"]] + [t[k] for k in METRICS] + [t["switches"], t["bursts"], t["gap_us"]/1000, t["context_mean"],
                  t["mean_wait_ms"], t["max_wait_ms"], t["overshoots"], t["late"]]
        lines.append(f'| {t["trace"]} | ' + " | ".join(map(paired.display, values)) + " |")
    lines += ["", "## Paced prefix relative to each control (%)", "",
              "| Round | Control | p50 | p95 | req/s | Uncached |", "|---|---|---:|---:|---:|---:|"]
    for n, group in groups.items():
        if len(group) != 3:
            continue
        for control in ("baseline", "prefix"):
            delta = change(group["paced"], group[control])
            name = "Fixed 160" if group["paced"]["fixed"] else str(n)
            pairs.append(dict(round=n, workers=group["paced"]["workers"], fixed=group["paced"]["fixed"], control=control, change_pct=delta))
            values = [paired.display(delta[k]) for k in METRICS] if delta else ["excluded"]*4
            lines.append(f'| {name} | {control} | ' + " | ".join(values) + " |")
    data["comparisons"] = pairs
    data["screen"] = {}
    lines += ["", "## Closed-loop median changes vs round-robin (%)",
              "", "Diagnostic only. Review the fixed control and individual rounds separately.", "",
              "| Workers | p50 | p95 | req/s | Uncached | Targets |", "|---|---:|---:|---:|---:|---|"]
    for workers in LOADS:
        result = screen([p["change_pct"] for p in pairs if p["workers"] == workers
                         and not p["fixed"] and p["control"] == "baseline"])
        data["screen"][workers] = result
        if result:
            values = [paired.display(result["median_pct"][k]) for k in METRICS]
            verdict = "met" if result["meets_targets"] else "missed"
            lines.append(f"| {workers} | " + " | ".join(values) + f" | {verdict} |")
    for name, content in [("pacing.json", json.dumps(data, indent=2, allow_nan=False)),
                          ("pacing.md", "\n".join(lines))]:
        tmp = folder/(name+".tmp")
        tmp.write_text(content+"\n")
        tmp.replace(folder/name)


def run(args):
    os.environ["no_proxy"] = "127.0.0.1,localhost"
    sessions = lab.agents(32, 20)
    args.tolerance_ms = 20 if args.smoke else 5
    args.pinned_image, args.snapshot = build.IMAGE, build.SNAPSHOT
    binary = args.bin_dir/"elida"
    data = dict(status="incomplete", kind="simulation" if args.smoke else "GPU",
                native=platform.python_version(), binary_sha256=build.sha(binary),
                workload_sha256=build.WORKLOAD, gap_us=2000, cap_us=CAP_US, window_us=5000, recent_releases=2, min_active=4,
                tolerance_ms=args.tolerance_ms, order=matrix(), trials=[])
    if hashlib.sha256(json.dumps(sessions, sort_keys=True).encode()).hexdigest() != build.WORKLOAD:
        raise ValueError("unexpected workload")
    if args.smoke:
        data["fixture_delay"] = args.fixture_delay
        data["fixture_sha256"] = build.sha(args.bin_dir/"fixture")
    else:
        if os.environ.get("LAB_MODEL", build.MODEL) != build.MODEL:
            raise ValueError("expected pinned model")
        data.update(image=build.IMAGE, model=build.MODEL, snapshot=build.SNAPSHOT)
        cards = subprocess.check_output(["nvidia-smi", "--query-gpu=name,memory.total,memory.used,driver_version",
                                          "--format=csv,noheader,nounits"], text=True).splitlines()
        if len(cards) != 2 or any("H100" not in card or not 78000 <= int(card.split(",")[1]) <= 83000
                                  or int(card.split(",")[2]) > 500 for card in cards):
            raise ValueError("expected two idle H100 80 GB devices")
        data["devices"] = cards
    folder = lab.HERE/"results"/(time.strftime("%Y%m%d-%H%M%S-pacing-")+secrets.token_hex(3))
    folder.mkdir(mode=0o700, parents=True)
    print(folder, flush=True)
    report(folder, data)
    counts = None
    with lab.replicas(args, diagnostic=True) as (endpoints, _):
        for spec in data["order"]:
            paired.check_stack(endpoints, args.smoke)
            if build.sha(binary) != data["binary_sha256"]:
                raise ValueError("binary changed during experiment")
            plan = d.schedule(sessions, spec["workers"], 200)
            args.lab_pacing = spec["profile"] == "paced"
            policy = "baseline" if spec["profile"] == "baseline" else "prefix"
            mode = policy if spec["fixed"] else "closed-"+policy
            path = folder/"{round}-{profile}.json".format(**spec)
            print(path.name, flush=True)
            summary, _ = d.trial(args, endpoints, sessions, plan, mode, d.targets(plan, policy), path, False)
            paired.check_stack(endpoints, args.smoke)
            paired.check_coverage(summary)
            trace = json.loads(path.read_text())
            rows = trace["requests"]
            observed = {(r["session"], r["turn"]): r["prompt_tokens"] for r in rows}
            if len(observed) != 640 or (counts is not None and observed != counts):
                raise ValueError("per-turn prompt usage changed")
            counts = observed
            if any((r["reason"] == "explicit") != (policy == "baseline") for r in rows):
                raise ValueError("unexpected routing policy")
            data["trials"].append(dict(**spec, **summary, **paired.trace_stats(trace),
                                       **pacing_stats(rows, args.lab_pacing), bursts=burst_count(rows),
                                       trace_sha256=build.sha(path)))
            report(folder, data)
    missed = any(t["late"] for t in data["trials"])
    data["status"] = "schedule missed" if missed else "complete"
    report(folder, data)
    return int(missed)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    parser = argparse.ArgumentParser(description=__doc__)
    kind = parser.add_mutually_exclusive_group(required=True)
    kind.add_argument("--smoke", action="store_true")
    kind.add_argument("--gpu", action="store_true")
    parser.add_argument("--pacing", action="store_true", required=True)
    parser.add_argument("--bin-dir", type=lambda p: Path(p).resolve(), required=True)
    parser.add_argument("--fixture-delay", action="store_true", help="simulate 60 ms to first text and 60 ms to close")
    args = parser.parse_args()
    if args.gpu and args.fixture_delay:
        parser.error("--fixture-delay requires --smoke")
    raise SystemExit(run(args))
