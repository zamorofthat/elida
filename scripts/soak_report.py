"""Assess ELIDA's synthetic workload. Short runs can only verify recovery."""

import json
import statistics
import sys


def assess(rows, seconds, stall_at, stall, restart_at, restart_s, crashed, killed, active):
    recovery_at = restart_at + restart_s + 30

    def in_fault(t):
        # A request can finish as late as the client's 120 second timeout.
        # Restarting the proxy also ends any outstanding stalled requests.
        return (stall_at - 10 <= t <= min(stall_at + stall + 130, recovery_at) or
                restart_at - 10 <= t <= recovery_at)

    if not rows or rows[-1]["kind"] != "summary":
        raise ValueError("missing final summary")
    intervals, summary = rows[:-1], rows[-1]
    if any(r["kind"] != "interval" for r in intervals):
        raise ValueError("expected one run with one final summary")
    steady = []
    previous = 0
    dropped = 0
    for r in intervals:
        # The generator reports cumulative drops, but per-interval errors.
        if not in_fault(r["elapsed_sec"]):
            steady.append(r)
            dropped += r["dropped"] - previous
        previous = r["dropped"]
    if not any(r["elapsed_sec"] > recovery_at and r["sent"] > r["errors"] for r in steady):
        raise ValueError("no successful interval after the restart")
    # The last tick can race the duration timer. Include completions through
    # worker shutdown, even when the last partial interval was never emitted.
    tail_sent = summary["sent"] - sum(r["sent"] for r in intervals)
    tail_errors = summary["errors"] - sum(r["errors"] for r in intervals)
    if not 0 <= tail_errors <= tail_sent or summary["dropped"] < previous:
        raise ValueError("summary disagrees with intervals")
    dropped += summary["dropped"] - previous
    sent = sum(r["sent"] for r in steady) + tail_sent
    errors = sum(r["errors"] for r in steady) + tail_errors
    if not sent or not summary["ok"] or summary["elapsed_sec"] < seconds:
        raise ValueError("no steady traffic or run ended early")
    if any(r.get("control_error") or not r.get("goroutines") for r in steady):
        raise ValueError("missing steady-state control measurements")
    rate = (errors + dropped) / (sent + dropped)
    print(f'{summary["sent"]} requests, {summary["errors"]} errors, {summary["dropped"]} dropped')
    print(f'Steady load had {errors} errors and {dropped} drops in {sent + dropped} attempts ({rate:.3%})')
    print(f'Latency in ms p50 {summary["p50_ms"]:.2f}, p95 {summary["p95_ms"]:.2f}, p99 {summary["p99_ms"]:.2f}')
    print(f'Peak goroutines {max(r["goroutines"] for r in steady)}, active after idle {active}')
    print(f'Kill probe HTTP {killed}, crash {crashed}, restart {restart_s}s')
    if crashed != "no" or killed != "403" or active != "0" or rate >= 0.001:
        raise ValueError("recovery or steady error budget failed")
    if seconds < 86400:
        return "short recovery check passed, 24-hour endurance unverified"

    # A 10 s sampler must cover the whole run, including both comparison hours.
    if len(intervals) < 0.95 * seconds / 10:
        raise ValueError("insufficient interval coverage")

    def hour(start):
        samples = [r for r in steady if start <= r["elapsed_sec"] < start + 3600]
        if len(samples) < 342 or any(not r.get("heap_live_bytes") for r in samples):
            raise ValueError("insufficient live heap measurements")
        return (statistics.median(r["active_sessions"] for r in samples),
                statistics.median(r["heap_live_bytes"] for r in samples))

    early_n, early = hour(3600)
    late_n, late = hour(seconds - 3600)
    if not early_n or early_n != late_n:
        raise ValueError("second and final hour session counts do not match")
    growth = (late - early) / early
    print(f'Median live heap at {early_n} sessions, hour two {early} bytes, final hour {late} bytes ({growth:+.2%})')
    if growth > 0.10:
        raise ValueError("live heap growth exceeded 10%")
    return "endurance workload passed, external fault checks require separate evidence"


if __name__ == "__main__":
    path, *args = sys.argv[1:]
    try:
        with open(path, encoding="utf-8") as data:
            result = assess([json.loads(line) for line in data], *map(int, args[:5]), *args[5:])
        print("RESULT", result)
    except (ValueError, KeyError, OSError) as error:
        sys.exit(f"INCOMPLETE OR FAILED — {error}")
