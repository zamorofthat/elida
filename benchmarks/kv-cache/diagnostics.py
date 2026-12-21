"""Unscored two-replica latency experiments. See README.md for the controls."""
import argparse
import collections
import concurrent.futures
import contextlib
import hashlib
import json
import math
import os
from pathlib import Path
import random
import re
import secrets
import signal
import statistics
import subprocess
import tempfile
import threading
import time

import lab
from lab import kv


def schedule(sessions, workers, interval):
    """Each lane has absolute deadlines. Never overlap turns in a session."""
    lanes = [[] for _ in range(workers)]
    for i, turns in enumerate(sessions):
        lane = i % workers
        for turn in range(len(turns)):
            tick = len(lanes[lane])
            # An even worker count would otherwise make round-robin sticky.
            slot = lane ^ 1 if tick % 2 and (lane ^ 1) < workers else lane
            lanes[lane].append(((tick + slot / workers) * interval, i, turn))
    return lanes


def targets(plan, mode):
    picker = lab.Targets(mode)
    return {(i, turn): picker.pick(i) for _, i, turn in sorted(x for lane in plan for x in lane)}


def join(rows, traces):
    """Serial turns per session, concurrent across sessions. Reject ambiguous traces."""
    by_session = collections.defaultdict(list)
    for trace in traces:
        by_session[trace["session"]].append(trace)
    for group in by_session.values():
        group.sort(key=lambda t: t["start_us"])
    if len(rows) != len(traces):
        raise ValueError("missing or extra proxy traces")
    joined = []
    for row in rows:
        group = by_session[row["session"]]
        if row["turn"] >= len(group):
            raise ValueError("missing session turn")
        t = group[row["turn"]]
        if (t["attempts"] != 1 or t["replica"] not in lab.REPLICAS or
                (row["backend"] and row["backend"] != t["replica"]) or
                not 0 <= t["decision_us"] <= t["dispatch_us"] < t["first_us"] <= t["end_us"]):
            raise ValueError("ambiguous dispatch or incomplete timing")
        joined.append(dict(row, **t, upstream_us=t["first_us"] - t["dispatch_us"]))
    return joined


def iteration(line):
    # vLLM 0.35 logger. Never retain unfiltered container logs.
    match = re.search(r"Iteration\((\d+)\): (\d+) context requests, (\d+) context tokens, "
                      r"(\d+) generation requests, (\d+) generation tokens"
                      r"(?:, iteration elapsed time: ([\d.]+) ms)?", line)
    if not match or "(dummy)" in line:
        return None
    index, context, tokens, generation, generated, elapsed = match.groups()
    return dict(index=int(index), context=int(context), context_tokens=int(tokens),
                generation=int(generation), generation_tokens=int(generated),
                elapsed_ms=float(elapsed) if elapsed else None)


PHASES = ("request_queue_time_seconds", "request_prefill_time_seconds", "time_to_first_token_seconds")
GAUGES = ("num_requests_running", "num_requests_waiting", "kv_cache_usage_perc")


def metrics(raw):
    result = collections.defaultdict(float)
    for line in raw.decode().splitlines():
        if not line.startswith("vllm:"):
            continue
        name = line[5:].split("{", 1)[0].split()[0]
        if name in GAUGES or name.removesuffix("_count").removesuffix("_sum") in PHASES:
            result[name] += float(line.split()[-1])
    return dict(result)


def mean_ms(before, after, metric, requests):
    try:
        n = after[metric + "_count"] - before[metric + "_count"]
        total = after[metric + "_sum"] - before[metric + "_sum"]
    except KeyError:
        return None
    if n == requests and n > 0 and math.isfinite(total) and total >= 0:
        return round(1000 * total / n, 5)
    return None


def peak_inflight(rows, gpu):
    # Half-open intervals from transport dispatch through proxy handler completion.
    changes = []
    for r in rows:
        if r["replica"] == gpu:
            changes.append((r["start_us"] + r["dispatch_us"], 1))
            changes.append((r["start_us"] + r["end_us"], -1))
    active = peak = 0
    for _, change in sorted(changes):
        active += change
        peak = max(peak, active)
    return peak


def comparable(a, b):
    return (a["late"] is None) == (b["late"] is None) and not (a["late"] or b["late"])


def snapshot(endpoints):
    return {gpu: metrics(lab.read_local(lab.LOCAL + str(endpoints[letter]) + "/metrics"))
            for gpu, letter in zip(lab.REPLICAS, ("A", "B"))}


def batches(container, start, stop):
    cmd = ["docker", "logs", "--timestamps", "--since", str(start), "--until", str(stop), container]
    logs = subprocess.check_output(cmd, stderr=subprocess.STDOUT, text=True)
    for line in logs.splitlines():
        batch = iteration(line)
        if batch:
            yield dict(batch, utc=line.split()[0])


def monitor(endpoints, stop, samples):
    while not stop.wait(.1):
        now = time.time_ns() // 1000
        values = snapshot(endpoints)
        for gpu, series in values.items():
            samples.append(dict(utc_us=now, replica=gpu, **{k: series.get(k) for k in GAUGES}))


def replay_workers(work, workers, closed, play):
    # Openers and worker startup can take hundreds of milliseconds. Start the
    # fixed schedule only when all lanes have arrived, irrespective of setup cost.
    origin = None

    def start():
        nonlocal origin
        origin = time.monotonic()

    barrier = threading.Barrier(workers, action=start, timeout=30)
    lock = threading.Lock()

    def run(item):
        if closed:
            with lock:
                if origin is None:
                    start()
        else:
            barrier.wait()
        return play(item, origin)

    runs, elapsed = kv.timed_replay(work, workers, run)
    return runs, elapsed if closed else time.monotonic() - origin


def measure(args, endpoints, replay):
    samples = []
    before = snapshot(endpoints)
    start = time.time()
    stop = threading.Event()
    with concurrent.futures.ThreadPoolExecutor(1) as pool:
        sampler = pool.submit(monitor, endpoints, stop, samples)
        try:
            runs, elapsed = replay()
        finally:
            stop.set()
        sampler.result()
    rows = [r for run in runs for r in run]
    if not args.smoke:
        # Allow the engine to publish the final metrics and log entries.
        time.sleep(.25)
    end = time.time()
    after = snapshot(endpoints)
    steps = []
    if not args.smoke:
        for gpu, container in endpoints["containers"].items():
            steps.extend(dict(batch, replica=gpu) for batch in batches(container, start, end))
    return rows, elapsed, before, after, samples, steps


def trial(args, endpoints, sessions, plan, mode, assigned, path, cache_off):
    closed = mode.startswith("closed-")
    policy = mode.removeprefix("closed-")
    config = "prefix" if policy == "prefix" else "baseline"
    workers = len(plan)
    picker = lab.Targets(policy)
    with tempfile.TemporaryFile() as output, contextlib.ExitStack() as stack:
        url, _, env = stack.enter_context(lab.gateway(args, endpoints, config, output=output))
        controls = lab.verify(url, env, cache_off=cache_off)
        if not args.smoke:
            time.sleep(.25)  # Keep the last isolation probe out of the log and metric deltas.

        def play(item, origin):
            i, lane = item
            work = [(None, i, j) for j in range(len(lane))] if closed else lane
            rows = []
            for due, session, turn in work:
                target = picker.pick(session) if closed else assigned[session, turn]
                if not closed:
                    time.sleep(max(0, origin + due / 1000 - time.monotonic()))
                row = kv.send(url, env["KV_KEY_A"], f"lab-{session}", sessions[session][turn],
                              target, origin=origin)
                if target and row["backend"] != target:
                    raise ValueError("explicit destination not confirmed")
                if row.get("ttft_ms") is None or row.get("cached_prompt_tokens") is None:
                    raise ValueError("missing first text or token usage")
                if cache_off and row["cached_prompt_tokens"] != 0:
                    raise ValueError("cache-off control reported reuse")
                rows.append(dict(row, session=session, turn=turn, due_ms=due,
                                 lag_ms=None if closed else round(row["sent_ms"] - due, 3)))
            return rows

        raw, elapsed, before, after, samples, steps = measure(
            args, endpoints, lambda: replay_workers(sessions if closed else plan, workers, closed, play))
        # The final SSE chunk can reach the client before the proxy writes its trace.
        stack.close()
        output.seek(0)
        traces = [json.loads(line[9:]) for line in output if line.startswith(b"KV_TRACE ")]
        rows = join(raw, traces)

    if len(rows) != sum(map(len, sessions)):
        raise ValueError("request count mismatch")
    if policy == "prefix" and any(row["reason"] == "explicit" for row in rows):
        raise ValueError("automatic routing did not run")
    path.write_text(json.dumps(dict(requests=rows, samples=samples, iterations=steps,
                                    before=before, after=after), allow_nan=False))
    summary = kv.summarize(rows)
    summary.update(mode=mode, trace=path.name, controls=controls,
                   rps=round(len(rows) / elapsed, 2),
                   late=sum(r["lag_ms"] > args.tolerance_ms for r in rows) if not closed else None,
                   max_lag_ms=max(r["lag_ms"] for r in rows) if not closed else None,
                   **{k + "_p50": statistics.median(r[k] for r in rows)
                      for k in ("decision_us", "dispatch_us", "upstream_us", "first_us")})
    summary["replicas"] = {}
    for gpu in lab.REPLICAS:
        count = sum(r["replica"] == gpu for r in rows)
        phases = {k.removesuffix("_seconds") + "_mean_ms": mean_ms(before[gpu], after[gpu], k, count)
                  for k in PHASES}
        batches_here = [s["context"] + s["generation"] for s in steps if s["replica"] == gpu]
        summary["replicas"][gpu] = dict(requests=count, iterations=len(batches_here),
                                        peak_inflight=peak_inflight(rows, gpu),
                                        batch_p50=statistics.median(batches_here) if batches_here else None,
                                        **phases)
        if not args.smoke and count and (None in phases.values() or not batches_here):
            raise RuntimeError(f"incomplete vLLM timing data for {gpu}, inspect {path}")
    return summary, {(r["session"], r["turn"]): r["replica"] for r in rows}


def report(folder, data):
    (folder / "diagnostic.json").write_text(json.dumps(data, indent=2, allow_nan=False))
    lines = ["# KV latency diagnostic · unscored", "", f'{data["kind"]} · {data["status"]}', "",
             "Timing columns show medians in milliseconds. Dispatch includes the KV decision. "
             "Upstream runs from dispatch through first text at the proxy.", "",
             "| Workers | Repeat | Cache | Profile | Client | Decision | Dispatch | Upstream | GPU A/B | Late |",
             "|---:|---:|---|---|---:|---:|---:|---:|---|---:|"]
    for t in data["trials"]:
        split = "/".join(str(r["requests"]) for r in t["replicas"].values())
        late = t["late"] if t["late"] is not None else "—"
        lines.append(f'| {t["workers"]} | {t["repeat"]} | {t["phase"]} | {t["mode"]} | '
                     f'{t["p50_ms"]} | {t["decision_us_p50"]/1000:.3f} | {t["dispatch_us_p50"]/1000:.3f} | '
                     f'{t["upstream_us_p50"]/1000:.3f} | {split} | {late} |')
    lines.extend(["", "## Paired median changes", "",
                  "Positive values mean slower first text. Late fixed schedules are excluded.", "",
                  "| Workers | Repeat | Comparison | Change (ms) |", "|---:|---:|---|---:|"])
    for pair in data["comparisons"]:
        change = pair["change_ms"] if pair["change_ms"] is not None else "excluded"
        lines.append(f'| {pair["workers"]} | {pair["repeat"]} | {pair["comparison"]} | {change} |')
    if data["kind"] == "GPU":
        lines.extend(["", "## Per-replica measurements", "",
                      "Queue, prefill and first-token times are means in milliseconds. "
                      "Peak counts requests in flight at the proxy.", "",
                      "| Trace | Replica | Peak | Batch p50 | Queue | Prefill | First token |",
                      "|---|---|---:|---:|---:|---:|---:|"])
        for t in data["trials"]:
            for name, gpu in t["replicas"].items():
                if gpu["requests"]:
                    lines.append(f'| {t["trace"]} | {name} | {gpu["peak_inflight"]} | {gpu["batch_p50"]} | '
                                 f'{gpu["request_queue_time_mean_ms"]} | {gpu["request_prefill_time_mean_ms"]} | '
                                 f'{gpu["time_to_first_token_mean_ms"]} |')
    (folder / "diagnostic.md").write_text("\n".join(lines) + "\n")


def experiment(args, folder, sessions, data):
    rng = random.Random(args.seed)
    assignments = {}
    results = {}
    phases = ("on", "off", "restored") if args.cache_control else ("on",)
    for phase in phases:
        with lab.replicas(args, diagnostic=True, cache_off=phase == "off") as (endpoints, _):
            for workers in args.workers:
                plan = schedule(sessions, workers, args.interval_ms)
                for repeat in range(1, args.repeats + 1):
                    key = (workers, repeat)
                    group = results.setdefault(key, {})
                    modes = ["baseline", "forced"]
                    if phase == "on":
                        modes.extend(["sticky", "prefix", "closed-baseline", "closed-prefix"])
                    rng.shuffle(modes)
                    if phase == "on" and modes.index("prefix") > modes.index("forced"):
                        modes.reverse()
                    for mode in modes:
                        print(phase, workers, repeat, mode, flush=True)
                        path = folder / f"{phase}-{workers}-{repeat}-{mode}.json"
                        requested = assignments[key] if mode == "forced" else targets(plan, mode)
                        row, actual = trial(args, endpoints, sessions, plan, mode, requested, path, phase == "off")
                        if mode == "prefix":
                            assignments[key] = actual
                        if mode in ("baseline", "sticky", "forced") and requested != actual:
                            raise RuntimeError("observed assignments diverged")
                        row.update(phase=phase, workers=workers, repeat=repeat)
                        data["trials"].append(row)
                        group[phase, mode] = row
                        report(folder, data)

                    def compare(label, a, b):
                        delta = round(a["p50_ms"] - b["p50_ms"], 3) if comparable(a, b) else None
                        data["comparisons"].append(dict(workers=workers, repeat=repeat,
                                                        comparison=label, change_ms=delta))

                    if phase == "on":
                        for mode, ref in (("closed-prefix", "closed-baseline"), ("prefix", "baseline"),
                                          ("sticky", "baseline"), ("prefix", "forced"),
                                          ("forced", "baseline")):
                            compare(f"{mode} minus {ref}", group[phase, mode], group[phase, ref])
                    else:
                        compare(f"forced minus baseline ({phase})", group[phase, "forced"], group[phase, "baseline"])
                        for mode in modes:
                            compare(f"{mode} {phase} minus on", group[phase, mode], group["on", mode])
                    report(folder, data)


def main():
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    os.environ["no_proxy"] = "127.0.0.1,localhost"
    parser = argparse.ArgumentParser(description=__doc__)
    kind = parser.add_mutually_exclusive_group(required=True)
    kind.add_argument("--smoke", action="store_true")
    kind.add_argument("--gpu", action="store_true")
    parser.add_argument("--diagnose", action="store_true", required=True)
    parser.add_argument("--bin-dir", type=Path, required=True, help=argparse.SUPPRESS)
    parser.add_argument("--workers", type=int, nargs="+")
    parser.add_argument("--sessions", type=int)
    parser.add_argument("--turns", type=int)
    parser.add_argument("--repeats", type=int)
    parser.add_argument("--seed", type=int, default=42)
    parser.add_argument("--interval-ms", type=float, help="cycle time per worker")
    parser.add_argument("--tolerance-ms", type=float)
    parser.add_argument("--cache-control", action="store_true", help="add cache-off and restored stacks")
    args = parser.parse_args()
    args.bin_dir = args.bin_dir.resolve()
    args.workers = args.workers or ([2] if args.smoke else [4, 8, 16, 32, 64])
    for field, smoke, gpu in [("sessions", 6, 100), ("turns", 4, 20), ("repeats", 1, 3),
                              ("interval_ms", 60, 200), ("tolerance_ms", 20, 5)]:
        if getattr(args, field) is None:
            setattr(args, field, smoke if args.smoke else gpu)
    if any(not math.isfinite(n) or n <= 0 for n in args.workers + [
            args.sessions, args.turns, args.repeats, args.interval_ms, args.tolerance_ms]):
        parser.error("counts and durations must be positive and finite")
    if len(set(args.workers)) != len(args.workers) or max(args.workers) > args.sessions:
        parser.error("worker counts must be unique and cannot exceed session count")
    sessions = lab.agents(args.sessions, args.turns)
    folder = lab.HERE / "results" / (time.strftime("%Y%m%d-%H%M%S-diag-") + secrets.token_hex(3))
    folder.mkdir(mode=0o700, parents=True)
    print(folder, flush=True)
    data = dict(kind="Simulation" if args.smoke else "GPU", status="incomplete",
                commit=subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip(),
                binary_sha256=hashlib.sha256((args.bin_dir / "elida").read_bytes()).hexdigest(),
                model="fixture" if args.smoke else os.getenv("LAB_MODEL", "Qwen/Qwen2.5-7B-Instruct"),
                workload_sha256=hashlib.sha256(json.dumps(sessions, sort_keys=True).encode()).hexdigest(),
                options={k: v for k, v in vars(args).items() if k != "bin_dir"},
                trials=[], comparisons=[])
    report(folder, data)
    experiment(args, folder, sessions, data)
    excluded = any(pair["change_ms"] is None for pair in data["comparisons"])
    data["status"] = "schedule missed" if excluded else "complete"
    report(folder, data)
    return int(excluded)


if __name__ == "__main__":
    raise SystemExit(main())
