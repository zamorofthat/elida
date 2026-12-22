"""Unscored two-replica latency experiments. See README.md for the controls."""
import argparse
import collections
import concurrent.futures
import contextlib
import gc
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


def join(rows, traces, *, assigned=None):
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
        if assigned is not None:
            target = assigned[row["session"], row["turn"]]
            if target and (t["replica"] != target or t["reason"] != "explicit"):
                raise ValueError("explicit destination not confirmed")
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


def pair_change(a, b):
    if comparable(a, b):
        return dict(change_ms=round(a["p50_ms"] - b["p50_ms"], 3))
    return dict(change_ms=None, excluded="late send" if a["late"] or b["late"] else "different pacing")


def classify_send(row, tolerance_ns):
    if "due_ns" not in row:
        return "unknown" if row["lag_ms"] * 1e6 > tolerance_ns else None
    order = ["ready_ns", "wake_ns", "send_ns", "first_text_ns", "done_ns"]
    if row.get("prior_done_ns") is not None:
        order.insert(0, "prior_done_ns")
    times = [row.get(key) for key in order]
    due = row["due_ns"]
    if (type(due) is not int or due < 0 or any(type(t) is not int for t in times)
            or times != sorted(times) or row["wake_ns"] < due):
        raise ValueError("invalid or early native timeline")
    for field, label in [("prior_done_ns", "prior_response"), ("ready_ns", "prepare"),
                         ("wake_ns", "wake"), ("send_ns", "dispatch")]:
        if row.get(field) is not None and row[field] > due + tolerance_ns:
            return label
    return None


def fixed_lane(item, origin_ns, prepare):
    lane, work, req, ready = item
    rows = []
    prior = lag = None
    for due, i, j in work:
        if rows:
            req = prepare(i, j)
            ready = time.monotonic_ns()
        deadline = round(due * 1e6)
        while True:
            wake = time.monotonic_ns() - origin_ns
            left = deadline - wake
            if left <= 0:
                break
            # Leave room for coalescing of long sleeps without busy waiting.
            time.sleep(min(.030, left / 1e9))
        row = kv.send_prepared(req, origin_ns=origin_ns)
        row.update(session=i, turn=j, lane=lane, due_ms=due, due_ns=deadline,
                   ready_ns=ready - origin_ns, wake_ns=wake, prior_done_ns=prior, prior_lag_ns=lag)
        prior, lag = row["done_ns"], row["send_ns"] - deadline
        rows.append(row)
    return rows


def timing(rows, tolerance_ms, *, independent=False):
    limit = round(tolerance_ms * 1e6)
    delays = []
    for r in rows:
        lag = r["send_ns"] - r["due_ns"]
        r["lag_ms"] = lag / 1e6
        if independent:
            r["late_reason"] = "relative_error" if abs(lag) > limit else None
            delays.append(r["lag_ms"] + r["ttft_ms"])
        else:
            r["late_reason"] = classify_send(r, limit)
            delays.append((r["first_text_ns"] - r["due_ns"]) / 1e6)
    delays.sort()
    misses = [r for r in rows if r["late_reason"]]
    last = max(r["due_ns"] for r in rows)
    return dict(late=len(misses), clock_origin="first_send" if independent else "barrier",
                planned_rps=round((len(rows)-1)*1e9/last, 4) if last else None,
                causes=dict(collections.Counter(r["late_reason"] for r in misses)),
                late_by_lane=dict(collections.Counter(r["lane"] for r in misses)),
                late_by_turn=dict(collections.Counter(r["turn"] for r in misses)),
                max_lag_ms=max(abs(r["lag_ms"]) for r in rows),
                due_to_first_p50_ms=delays[math.ceil(.5*len(rows))-1],
                due_to_first_p95_ms=delays[math.ceil(.95*len(rows))-1])


def replay_workers(work, workers, closed, play, setup=None):
    # Openers and worker startup can take hundreds of milliseconds. Start the
    # fixed schedule only when all lanes have arrived, irrespective of setup cost.
    origin = None

    def start():
        nonlocal origin
        origin = time.monotonic() if closed else time.monotonic_ns()

    barrier = threading.Barrier(workers, action=start, timeout=30)
    lock = threading.Lock()

    def run(item):
        if closed:
            with lock:
                if origin is None:
                    start()
        else:
            try:
                if setup:
                    item = setup(item)
                barrier.wait()
            except BaseException:
                barrier.abort()
                raise
        return play(item, origin)

    # Cyclic collections can stall all lanes. Defer them only for the
    # bounded fixed trial, outside its measured interval, even on errors.
    defer_gc = not closed and gc.isenabled()
    if defer_gc:
        gc.disable()
    try:
        runs, elapsed = kv.timed_replay(work, workers, run)
        return runs, elapsed if closed else (time.monotonic_ns() - origin) / 1e9
    finally:
        if defer_gc:
            gc.enable()
            gc.collect()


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


def trial(args, endpoints, sessions, plan, mode, assigned, path, cache_off, *, driver=None):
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
            i, turns = item
            rows = []
            for j, body in enumerate(turns):
                target = picker.pick(i)
                row = kv.send(url, env["KV_KEY_A"], f"lab-{i}", body, target, origin=origin)
                if target and row["backend"] != target:
                    raise ValueError("explicit destination not confirmed")
                rows.append(dict(row, session=i, turn=j, due_ms=None, lag_ms=None))
            return rows

        def prepare(i, j):
            return kv.prepare(url, env["KV_KEY_A"], f"lab-{i}", sessions[i][j], assigned[i, j])

        def setup(item):
            lane, work = item
            req = prepare(*work[0][1:])
            return lane, work, req, time.monotonic_ns()

        def replay():
            if driver:
                if closed:
                    raise ValueError("independent replay requires a fixed schedule")
                return driver(url, env, sessions, plan, assigned)
            if closed:
                return replay_workers(sessions, workers, True, play)
            return replay_workers(plan, workers, False,
                                  lambda item, origin: fixed_lane(item, origin, prepare), setup)

        raw, elapsed, before, after, samples, steps = measure(args, endpoints, replay)
        expected = {(i, j) for i, turns in enumerate(sessions) for j in range(len(turns))}
        if len(raw) != len(expected) or {(r["session"], r["turn"]) for r in raw} != expected:
            raise ValueError("missing or duplicate request identities")
        for row in raw:
            if row.get("ttft_ms") is None or row.get("cached_prompt_tokens") is None:
                raise ValueError("missing first text or token usage")
            if cache_off and row["cached_prompt_tokens"] != 0:
                raise ValueError("cache-off control reported reuse")
        schedule_stats = dict(late=None, max_lag_ms=None) if closed else timing(
            raw, args.tolerance_ms, independent=driver is not None)
        # The final SSE chunk can reach the client before the proxy writes its trace.
        stack.close()
        output.seek(0)
        traces = [json.loads(line[9:]) for line in output if line.startswith(b"KV_TRACE ")]
        rows = join(raw, traces, assigned=None if closed else assigned)

    if policy == "prefix" and any(row["reason"] == "explicit" for row in rows):
        raise ValueError("automatic routing did not run")
    if not math.isfinite(elapsed) or elapsed <= 0:
        raise ValueError("invalid trial duration")
    path.write_text(json.dumps(dict(requests=rows, elapsed_s=elapsed, samples=samples, iterations=steps,
                                    before=before, after=after), allow_nan=False))
    summary = kv.summarize(rows)
    summary.update(mode=mode, trace=path.name, controls=controls,
                   elapsed_s=elapsed, rps=len(rows) / elapsed,
                   **schedule_stats,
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
        change = pair["change_ms"] if pair["change_ms"] is not None else pair["excluded"]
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
                        data["comparisons"].append(dict(workers=workers, repeat=repeat,
                                                        comparison=label, **pair_change(a, b)))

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
