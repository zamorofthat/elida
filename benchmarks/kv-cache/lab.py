"""Compare ELIDA routing profiles on local replicas or a two-GPU Compose host."""
import argparse
import contextlib
import hashlib
import itertools
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parents[1] / "scripts"))
import kv_bench as kv

MODES = ("baseline", "sticky", "affinity", "prefix", "events")
REPLICAS = ("gpu-a", "gpu-b")
LOCAL = "http://127.0.0.1:"


class Targets:
    def __init__(self, mode):
        self.mode = mode
        self.order = itertools.cycle(REPLICAS)
        self.lock = threading.Lock()

    def pick(self, session):
        if self.mode == "baseline":
            with self.lock:
                return next(self.order)
        if self.mode == "sticky":
            return REPLICAS[session % 2]
        return None


def synthetic(sessions, turns):
    """Deterministic shared system prompts and distinct growing conversations."""
    result = []
    for i in range(sessions):
        rules = " ".join(f"File {j} belongs to module {j % 9}." for j in range(160))
        history = [dict(role="system", content=f"Team {i // 2 % 4}. Reply with OK. {rules}")]
        thread = []
        for j in range(turns):
            history.append(dict(role="user", content=f"Review task {i} step {j}. " +
                                "Check changes against the module index. " * 12))
            thread.append(dict(model="lab-model", temperature=0, max_tokens=8,
                               messages=history.copy()))
            history.append(dict(role="assistant", content="OK"))
        result.append(thread)
    return result


def load_sessions(path):
    sessions = {}
    with path.open(encoding="utf8") as source:
        for line in source:
            item = json.loads(line)
            body = item["body"]
            if body.get("model") != "lab-model" or not body.get("messages"):
                raise ValueError("every turn needs model lab-model and chat messages")
            sessions.setdefault(item["session_id"], []).append(body)
    if not sessions:
        raise ValueError("empty workload")
    return list(sessions.values())


def gates(base, row):
    return dict(coverage=all(r["reported"] >= .95 * r["requests"] for r in (base, row)),
                timing=all(r["timed"] == r["requests"] for r in (base, row)),
                median=row["p50_ms"] <= .8 * base["p50_ms"],
                tail=row["p95_ms"] <= base["p95_ms"],
                throughput=row["rps"] >= .95 * base["rps"])


@contextlib.contextmanager
def child(command, **kwargs):
    proc = subprocess.Popen(command, **kwargs)
    try:
        yield proc
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        if proc.stdout:
            proc.stdout.close()


def ports():
    with socket.socket() as a, socket.socket() as b:
        for sock in (a, b):
            sock.bind(("127.0.0.1", 0))
        return a.getsockname()[1], b.getsockname()[1]


def read_local(url, key=None):
    req = urllib.request.Request(url, headers={("X-API-Key" if "/control/" in url else "X-Elida-API-Key"): key} if key else {})
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), kv.NoRedirect)
    with opener.open(req, timeout=5) as resp:
        return resp.read()


@contextlib.contextmanager
def replicas(args):
    if args.smoke:
        with contextlib.ExitStack() as stack:
            endpoints = {}
            for letter in ("A", "B"):
                proc = stack.enter_context(child([args.bin_dir / "fixture"], stdout=subprocess.PIPE))
                endpoints[letter], endpoints["EVENT_" + letter] = map(int, proc.stdout.readline().split())
            yield endpoints
        return
    project = "elida-kv-" + secrets.token_hex(5)
    compose = ["docker", "compose", "-p", project, "-f", str(HERE / "docker-compose.yml")]
    env = dict(os.environ, LAB_GRAFANA_PASSWORD=secrets.token_hex(24))
    try:
        subprocess.run(compose + ["up", "-d", "--wait", "--wait-timeout", "1800"],
                       check=True, env=env)
        print("Monitoring on localhost ports 13000 (Grafana) and 19090 (Prometheus).")
        for port in (18000, 18001):
            metrics = read_local(LOCAL + str(port) + "/metrics")
            for name in (b"vllm:num_requests_waiting", b"vllm:kv_cache_usage_perc"):
                if name not in metrics:
                    raise RuntimeError(f"missing {name!r} on {port}")
        yield dict(A=18000, B=18001, EVENT_A=15557, EVENT_B=15558)
    finally:
        subprocess.run(compose + ["down", "--volumes"], check=True, env=env)


@contextlib.contextmanager
def gateway(args, endpoints, mode):
    proxy, control = ports()
    config = HERE / "configs"
    text = (config / "common.yaml").read_text() + (config / f"{mode}.yaml").read_text()
    for key, value in dict(endpoints, PROXY=proxy, CONTROL=control).items():
        text = text.replace(f"@{key}@", str(value))
    # Prevent an operator's usual ELIDA overrides and provider keys entering the lab.
    env = {k: os.environ[k] for k in ("PATH", "HOME", "TMPDIR") if k in os.environ}
    for key in ("KV_KEY_A", "KV_KEY_B", "LAB_CONTROL", "ELIDA_CACHE_SALT_SECRET"):
        env[key] = secrets.token_hex(32)
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp) / "lab.yaml"
        path.write_text(text)
        with child([args.bin_dir / "elida", "--config", path], cwd=tmp, env=env, stdout=subprocess.DEVNULL) as proc:
            api = LOCAL + str(control) + "/control/"
            for _ in range(200):
                if proc.poll() is not None:
                    raise RuntimeError(f"ELIDA exited during {mode} startup")
                try:
                    read_local(api + "health")
                    read_local(LOCAL + str(proxy) + "/v1/models", env["KV_KEY_A"])
                    break
                except OSError:
                    time.sleep(.05)
            else:
                raise RuntimeError("ELIDA did not become ready")
            yield LOCAL + str(proxy), api, env


def verify(url, env):
    evidence = {}
    for target in REPLICAS:
        nonce = secrets.token_hex(32)
        body = dict(model="lab-model", max_tokens=8, temperature=0,
                    messages=[dict(role="user", content=nonce + " repeat this phrase" * 500)])
        rows = [kv.send(url, env["KV_KEY_" + key], nonce, body, target) for key in "AABB"]
        counts = [row.get("cached_prompt_tokens") for row in rows]
        if any(r.get("backend") != target for r in rows) or kv.verdict(counts) != "pass":
            raise RuntimeError(f"Isolation failed or inconclusive on {target}: {counts}")
        evidence[target] = counts
    return evidence


def trial(args, endpoints, mode, workers, sessions):
    with gateway(args, endpoints, mode) as (url, api, env):
        evidence = verify(url, env)
        targets = Targets(mode)

        def replay(item):
            i, turns = item
            rows = []
            for body in turns:
                target = targets.pick(i)
                row = kv.send(url, env["KV_KEY_A"], f"lab-{i}", body, target)
                if target and row["backend"] != target:
                    raise RuntimeError("baseline replica mismatch")
                rows.append(row)
            return rows

        runs, seconds = kv.timed_replay(sessions, workers, replay)
        rows = list(itertools.chain.from_iterable(runs))
        observed = json.loads(read_local(api + "sessions", env["LAB_CONTROL"]))
        reasons = {}
        distribution = {}
        for session in observed["sessions"]:
            if not session["id"].startswith("alice:lab-"):
                continue
            for name, stats in session.get("cache_by_backend", {}).items():
                distribution[name] = distribution.get(name, 0) + stats["responses"]
                for route in stats.get("routes", []):
                    reasons.setdefault(route["route_reason"], []).append(route)
        if sum(distribution.values()) != len(rows):
            raise RuntimeError("session response counts disagree with replay")
        result = kv.summarize(rows)
        if not result["timed"]:
            raise RuntimeError("missing first-text timings")
        result.update(mode=mode, workers=workers, isolation=evidence, seconds=seconds,
                      rps=len(rows) / seconds, backends=distribution,
                      server=kv.summarize(list(itertools.chain.from_iterable(reasons.values()))),
                      by_reason=kv.report(reasons), sessions=kv.report(dict(enumerate(runs))))
        return result


def report(folder, data):
    lines = ["# KV routing lab", "", data["kind"] + " — " + data["status"], "",
             "| Workers | Profile | Requests | Reported | Hit ratio | Uncached tokens | Client p50 ms | Client p95 ms | Server p50 ms | Req/s | Verdict |",
             "|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---|"]
    for r in data["trials"]:
        ratio = r["token_hit_ratio"]
        cells = [r["workers"], r["mode"], r["requests"], r["reported"],
                 f"{ratio:.2%}" if ratio is not None else "unknown", r["uncached_tokens"],
                 round(r["p50_ms"], 2), round(r["p95_ms"], 2),
                 r["server"]["p50_ms"] if r["server"]["timed"] == r["requests"] else "partial",
                 round(r["rps"], 2), r["verdict"]]
        lines.append("| " + " | ".join(map(str, cells)) + " |")
    (folder / "report.json").write_text(json.dumps(data, indent=2) + "\n")
    (folder / "report.md").write_text("\n".join(lines) + "\n")


def main():
    import signal
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    os.environ["no_proxy"] = "127.0.0.1,localhost"
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--smoke", action="store_true")
    mode.add_argument("--gpu", action="store_true")
    parser.add_argument("--bin-dir", type=Path, required=True, help=argparse.SUPPRESS)
    parser.add_argument("--sessions", type=int)
    parser.add_argument("--turns", type=int)
    parser.add_argument("--workers", type=int, nargs="+")
    parser.add_argument("--workload", type=Path)
    args = parser.parse_args()
    args.bin_dir = args.bin_dir.resolve()
    workers = args.workers or ([1, 4] if args.smoke else [1, 4, 16, 32])
    if any(n < 1 for n in workers + [args.sessions, args.turns] if n is not None):
        parser.error("counts must be positive")
    if args.workload and (args.sessions or args.turns):
        parser.error("workload replaces synthetic sessions and turns")
    sessions = (load_sessions(args.workload) if args.workload else
                synthetic(args.sessions or (6 if args.smoke else 100),
                          args.turns or (4 if args.smoke else 20)))
    folder = HERE / "results" / (time.strftime("%Y%m%d-%H%M%S-") + secrets.token_hex(3))
    folder.mkdir(mode=0o700, parents=True)
    print(folder, flush=True)
    data = dict(kind="Simulation (unscored)" if args.smoke else "GPU",
                model="fixture" if args.smoke else os.getenv("LAB_MODEL", "Qwen/Qwen2.5-7B-Instruct"),
                commit=subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip(),
                client="urllib-opener-per-worker",
                workload_sha256=hashlib.sha256(json.dumps(sessions, sort_keys=True).encode()).hexdigest(),
                workers=workers, trials=[], status="incomplete")
    report(folder, data)
    failed = False
    with replicas(args) as endpoints:
        for count in workers:
            for name in MODES:
                print(count, name, flush=True)
                row = trial(args, endpoints, name, count, sessions)
                if name == "baseline":
                    base = row
                checks = gates(base, row)
                if args.smoke or name == "baseline":
                    checks = {k: checks[k] for k in ("coverage", "timing")}
                failures = [k for k, passed in checks.items() if not passed]
                row["checks"] = checks
                row["verdict"] = ", ".join(failures) or (
                    "unscored" if args.smoke else "reference" if name == "baseline" else "pass")
                failed |= bool(failures)
                data["trials"].append(row)
                report(folder, data)
    data["status"] = "failed checks" if failed else "complete"
    report(folder, data)
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
