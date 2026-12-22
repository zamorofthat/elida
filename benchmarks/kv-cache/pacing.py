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
WINDOW_US = 5000
GAP_US = 2000
MIN_ACTIVE = 4


def matrix():
    rounds = [(workers, profiles, False) for workers in LOADS
              for profiles in itertools.permutations(PROFILES)]
    rounds.append((32, PROFILES, True))
    return [dict(round=n, workers=workers, profile=profile, fixed=fixed)
            for n, (workers, profiles, fixed) in enumerate(rounds, 1) for profile in profiles]


def summarize_pairs(changes):
    if len(changes) != 6 or any(not c or any(c.get(k) is None for k in METRICS) for c in changes):
        return None
    med = {k: statistics.median(c[k] for c in changes) for k in METRICS}
    directions = {}
    for k in METRICS:
        better = sum(c[k] > 0 if k == "rps" else c[k] < 0 for c in changes)
        equal = sum(c[k] == 0 for c in changes)
        directions[k] = dict(better=better, equal=equal, worse=len(changes)-better-equal)
    return dict(median_pct=med, directions=directions)


def screen(changes):
    """Screen paired changes against round-robin only. Never certify a build."""
    result = summarize_pairs(changes)
    if result:
        med = result["median_pct"]
        result["meets_targets"] = (med["p50_ms"] < 0 and med["p95_ms"] <= 0
                                   and med["rps"] >= 10 and med["uncached_tokens"] <= -30)
    return result


def validate_history(group):
    # Snapshot and release use one monotonic clock per replica. The prior
    # count breaks timestamp ties and excludes later releases during queuing.
    releases = []
    last_snapshot = last_prior = last_active = 0
    for order, r in enumerate(sorted(group, key=lambda row: row["pace_order"]), 1):
        prior, active = r["pace_prior"], r["pace_active"]
        snap, release = r["pace_snapshot_ns"], r["pace_release_ns"]
        arrival = release - r["pace_wait_ns"]
        if (r["pace_order"] != order or not last_prior <= prior < order
                or not 0 <= active <= prior or active-last_active > prior-last_prior
                or not last_snapshot <= snap <= release or snap < arrival
                or (releases and release < releases[-1])
                or (prior and releases[prior-1] > snap)
                or (prior < len(releases) and releases[prior] < snap)):
            raise ValueError("inconsistent replica release history")
        recent = sum(snap-t < WINDOW_US*1000 for t in releases[max(0, prior-2):prior])
        eligible = active >= MIN_ACTIVE and recent == 2
        if r["pace_recent"] != recent or r["pace_eligible"] != eligible:
            raise ValueError("incorrect pacing eligibility")
        # Only spacing can use the release immediately before FIFO handoff.
        delay = max(0, min(CAP_US*1000, releases[-1]+GAP_US*1000-arrival)) if eligible else 0
        target = r["pace_target_us"] - r["pace_entry_us"]
        head = r["pace_head_us"] - r["pace_entry_us"]
        earliest = max(snap, releases[-1]) if releases else snap
        # Request-relative microsecond offsets each truncate independently.
        if (abs(target*1000-delay) >= 1000 or arrival+(head+1)*1000 <= earliest
                or (r["pace_wake_us"] and delay == 0) or release-arrival < delay):
            raise ValueError("incorrect pacing target or handoff")
        releases.append(release)
        last_snapshot, last_prior, last_active = snap, prior, active


def pacing_stats(rows, enabled):
    groups = collections.defaultdict(list)
    waits = []
    caps = delayed = timers = queue_only = queue_over = timer_over = 0
    fields = ("pace_entry_us", "pace_target_us", "pace_release_us", "pace_wait_ns", "pace_order",
              "pace_active", "pace_head_us", "pace_arm_us", "pace_wake_us", "pace_prior",
              "pace_recent", "pace_snapshot_ns", "pace_release_ns")
    for r in rows:
        if any(type(r.get(k)) is not int for k in fields) or type(r.get("pace_eligible")) is not bool:
            raise ValueError("missing diagnostic pacing evidence")
        if not enabled:
            if any(r[k] for k in fields) or r["pace_eligible"]:
                raise ValueError("pacing leaked into control")
            continue
        entry, target, release = r["pace_entry_us"], r["pace_target_us"], r["pace_release_us"]
        head, arm, wake = r["pace_head_us"], r["pace_arm_us"], r["pace_wake_us"]
        wait = r["pace_wait_ns"]
        if (not 0 <= entry <= target <= release <= r["dispatch_us"] or target-entry > CAP_US
                or wait < 0 or abs(wait-(release-entry)*1000) >= 1000):
            raise ValueError("invalid pacing timeline")
        if (not entry <= head <= release or (wake and not head <= arm <= target <= wake <= release)
                or (not wake and arm)):
            raise ValueError("invalid pressure or timer evidence")
        groups[r["replica"]].append(r)
        waits.append(wait)
        caps += target-entry == CAP_US
        delayed += target > entry
        timers += bool(wake)
        queue_only += not wake and r["pace_prior"] < r["pace_order"]-1
        queue_over += head-entry > 5000
        timer_over += bool(wake and arm-entry <= 5000 < wake-entry)
    for group in groups.values():
        validate_history(group)
    overshoots = sum(w > 5000000 for w in waits)
    return dict(mean_wait_ms=statistics.mean(waits)/1e6 if waits else 0,
                max_wait_ms=max(waits, default=0)/1e6, cap_hits=caps, delayed=delayed,
                timers_armed=timers, queue_only=queue_only, overshoots=overshoots,
                queue_over_5ms=queue_over, timer_over_5ms=timer_over,
                unattributed_over_5ms=overshoots-queue_over-timer_over)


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
    # Each checkpoint is an exact prefix of the frozen schedule. Do not
    # silently overwrite duplicate profiles or skip a missing comparison.
    plan = matrix()
    trials = data["trials"]
    if (len(trials) > len(plan) or (data["status"] != "incomplete" and len(trials) != len(plan))
            or any(t.get(k) != v for t, spec in zip(trials, plan) for k, v in spec.items())):
        raise ValueError("incomplete, duplicate or misordered pacing trials")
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
    data["screen"], data["vs_prefix"] = {}, {}
    lines += ["", "## Closed-loop median changes (%)", "",
              "Each cell shows the median and counts of better/equal/worse rounds. "
              "Targets apply only to round-robin comparisons. This diagnostic cannot qualify a release.", "",
              "| Workers | Control | p50 | p95 | req/s | Uncached | Targets |",
              "|---|---|---:|---:|---:|---:|---|"]
    for workers in LOADS:
        for control, key, summarize in (("baseline", "screen", screen),
                                        ("prefix", "vs_prefix", summarize_pairs)):
            result = summarize([p["change_pct"] for p in pairs if p["workers"] == workers
                                and not p["fixed"] and p["control"] == control])
            data[key][workers] = result
            if result:
                values = []
                for metric in METRICS:
                    counts = result["directions"][metric]
                    split = "/".join(str(counts[k]) for k in ("better", "equal", "worse"))
                    values.append(f'{paired.display(result["median_pct"][metric])} ({split})')
                verdict = "—"
                if control == "baseline":
                    verdict = "met" if result["meets_targets"] else "missed"
                lines.append(f"| {workers} | {control} | " + " | ".join(values) + f" | {verdict} |")
    lines += ["", "## Wait accounting", "",
              "Planned delays, timers and queue-only waits are separate counts. "
              "The final three columns split actual waits over 5 ms by phase.", "",
              "| Paced trial | Planned | Timers | Queue only | Queue >5 | Timer >5 | Unattributed |",
              "|---|---:|---:|---:|---:|---:|---:|"]
    for t in data["trials"]:
        if t["profile"] == "paced":
            counts = [t[k] for k in ("delayed", "timers_armed", "queue_only", "queue_over_5ms",
                                     "timer_over_5ms", "unattributed_over_5ms")]
            lines.append(f'| {t["trace"]} | ' + " | ".join(map(str, counts)) + " |")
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
                workload_sha256=build.WORKLOAD, gap_us=GAP_US, cap_us=CAP_US,
                window_us=WINDOW_US, recent_releases=2, min_active=MIN_ACTIVE,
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
