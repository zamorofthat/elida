"""Run a held-out suite through one trusted local adapter and ELIDA's reporter API."""
import argparse
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import threading
import time


class RejectedVerdict(ValueError):
    """Bad trial data can exclude one arm without losing other observations."""


def encode(value):
    return json.dumps(value, allow_nan=False, separators=(",", ":")).encode()


def reporter(port, key):
    # Loopback only. Never send the reporter key to a host or redirect from a plan.
    def request(path, body=None):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        try:
            data = encode(body) if body is not None else None
            conn.request("POST" if data else "GET", path, data,
                         {"Authorization": "Bearer "+key, "Content-Type": "application/json"})
            response = conn.getresponse()
            if response.status == 404 and data is None:
                return None
            if path == "/control/outcomes" and response.status in (400, 404, 409, 413):
                raise RejectedVerdict()
            if response.status not in (200, 201):
                raise ValueError(f"reporter API returned HTTP {response.status}")
            return json.load(response)
        finally:
            conn.close()
    return request


def invoke(command, job):
    env = os.environ.copy()
    for key in ("ELIDA_CI_REPORTER_KEY", "ELIDA_CONTROL_API_KEY", "ELIDA_REVIEWER_KEY"):
        env.pop(key, None)
    timeout = job["budget"]["max_duration_ms"]/1000
    # Read at most one byte beyond the verdict limit. The watchdog covers
    # both pipe I/O and waiting for exit, including a stalled adapter.
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, env=env, start_new_session=os.name == "posix") as proc:
        def stop():
            if os.name != "posix":
                proc.kill()
                return
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass

        deadline = time.monotonic()+timeout
        watchdog = threading.Timer(timeout, stop)
        watchdog.start()
        try:
            with proc.stdin:
                proc.stdin.write(encode(job))
            data = proc.stdout.read(4097)
            if len(data) > 4096:
                raise ValueError("oversize verdict")
            code = proc.wait()
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(command, timeout)
            if code:
                raise subprocess.CalledProcessError(code, command)
        finally:
            watchdog.cancel()
            watchdog.join()
            if proc.returncode is None:
                stop()
    return json.loads(data)


def outcome(job, verdict):
    required = {"status", "agent", "agent_version", "config_version", "model",
                "evaluator_version", "isolation", "enforcement"}
    optional = {"score", "retries", "cost_usd_micros", "failure_code"}
    if not isinstance(verdict, dict) or not required <= verdict.keys() <= required | optional:
        raise ValueError("unexpected verdict fields")
    # Keep the observed revisions, even on a mismatch. The server excludes
    # those runs instead of silently attributing them to the expected model.
    trial = {k: job[k] for k in ("workload_sha256", "budget", "repeat")}
    verdict = dict(verdict)
    for k in ("isolation", "enforcement"):
        trial[k] = verdict.pop(k)
    return dict(verdict, execution_id=job["execution_id"], task_id=job["task_id"], trial=trial)


def suite(plan, api, driver, wait):
    if "pairs" in plan:
        raise ValueError("the input plan must not contain run references")
    comparison = dict(plan, pairs=[])
    api("/control/comparisons", comparison)  # Validate before starting any work.
    # Each reference contains 32 hex digits and an RFC3339Nano timestamp.
    # Leave room for all bounded annotations in a compact experiment POST.
    ref = dict(execution_id="0"*32, start_time="2000-01-01T00:00:00.123456789+00:00")
    full = [dict(task_id=t, repeat=i, baseline=ref, candidate=ref)
            for t in plan["tasks"] for i in range(1, plan["repeats"]+1)]
    if len(encode(dict(plan, pairs=full))) > 32768-2304:
        raise ValueError("expanded comparison exceeds archive size limit")
    errors, pending = [], []
    for task in plan["tasks"]:
        for repeat in range(1, plan["repeats"]+1):
            pair = dict(task_id=task, repeat=repeat, baseline=None, candidate=None)
            comparison["pairs"].append(pair)
            order = ("baseline", "candidate")
            for side in (order if repeat % 2 else order[::-1]):
                job = dict(task_id=task, repeat=repeat, execution_id=secrets.token_hex(16),
                           revision=plan[side], evaluator_version=plan["evaluator_version"],
                           budget=plan["budget"], workload_sha256=plan["workload_sha256"])
                location = dict(task_id=task, repeat=repeat, side=side)
                try:
                    start = time.monotonic_ns()
                    verdict = driver(job)
                    elapsed = time.monotonic_ns()-start
                    record = outcome(job, verdict)
                    record["trial"]["elapsed_ms"] = max(1, (elapsed+999999)//1000000)
                    json.dumps(record, allow_nan=False)
                except (OSError, ValueError, subprocess.SubprocessError):
                    errors.append(dict(location, reason="adapter_failed"))
                    continue
                pending.append((pair, location, record))

    # Wait for ended sessions as a batch. Never attach to an active session
    # or refresh the start time to force a conflicting write.
    deadline = time.monotonic()+wait
    while pending:
        remaining = []
        for pair, location, record in pending:
            execution = record["execution_id"]
            view = api("/control/outcomes?execution_id="+execution)
            if view is None:
                remaining.append((pair, location, record))
                continue
            if view["outcome"] is not None:
                raise ValueError("execution already evaluated")
            ref = dict(execution_id=execution, start_time=view["start_time"])
            try:
                api("/control/outcomes", {**record, **ref})
            except RejectedVerdict:
                errors.append(dict(location, reason="verdict_rejected"))
                continue
            pair[location["side"]] = ref
        pending = remaining
        left = deadline-time.monotonic()
        if not pending or left <= 0:
            break
        time.sleep(min(1, left))
    errors.extend(dict(location, reason="history_unavailable") for _, location, _ in pending)
    return dict(comparison=comparison, report=api("/control/comparisons", comparison), errors=errors)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, default=9421)
    parser.add_argument("--wait", type=int, default=360, help="seconds to wait for history after the suite")
    parser.add_argument("plan", type=Path)
    parser.add_argument("adapter", nargs=argparse.REMAINDER, help="trusted command and its arguments")
    args = parser.parse_args()
    key = os.environ.get("ELIDA_CI_REPORTER_KEY")
    if not key or not args.adapter or args.wait < 0 or not 1 <= args.port <= 65535:
        parser.error("provide a reporter key, loopback port, nonnegative wait and adapter command")
    try:
        plan = json.loads(args.plan.read_bytes())
        result = suite(plan, reporter(args.port, key), lambda job: invoke(args.adapter, job), args.wait)
    except (OSError, ValueError, TypeError, KeyError, http.client.HTTPException) as exc:
        print(f"Comparison failed ({type(exc).__name__}). Check the plan and reporter access.", file=sys.stderr)
        return 2
    print(json.dumps(result, allow_nan=False, indent=2))
    return int(result["report"]["status"] != "ready_for_review")


if __name__ == "__main__":
    sys.exit(main())
