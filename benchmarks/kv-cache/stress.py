"""Untimed validation probes run only against the lab's second replica pair."""
import concurrent.futures
import json
import secrets
import threading
import time

from lab import LOCAL, REPLICAS, event_counts, event_delta, gateway, kv, read_local, verify


def prompt(words=600):
    return dict(model="lab-model", temperature=0, max_tokens=8,
                messages=[dict(role="user", content=secrets.token_hex(32) + " repeat" * words)])


def route_records(api, env, session):
    sessions = json.loads(read_local(api + "sessions", env["LAB_CONTROL"]))["sessions"]
    entry = next(s for s in sessions if s["id"] == "alice:" + session)
    return {name: stats["routes"] for name, stats in entry["cache_by_backend"].items()}


def routes(api, env, session):
    return {name: [row["route_reason"] for row in records]
            for name, records in route_records(api, env, session).items()}


def pressure(url, api, env, events=True):
    # Seed a known prefix on each replica. Force the larger working set
    # through both replicas, then probe the original prefixes on those same
    # replicas. A route change must never look like a successful eviction.
    key = env["KV_KEY_A"]
    sentinel = prompt(1536)

    def probe(name):
        rows = [kv.send(url, key, "sentinel", sentinel, name) for _ in range(2)]
        if any(row["backend"] != name for row in rows):
            raise RuntimeError("sentinel reached the wrong replica")
        return [row.get("cached_prompt_tokens") for row in rows]

    cached = {name: probe(name) for name in REPLICAS}
    # Keep an automatically routed session live across the same eviction.
    # Its different prompt cannot warm either explicit sentinel.
    conversation = prompt(1536)
    kv.send(url, key, "live", conversation)
    before = event_counts(api, env) if events else {}
    for i in range(32):
        for replica in REPLICAS:
            row = kv.send(url, key, f"pressure-{i}", prompt(3072), replica)
            if row["backend"] != replica:
                raise RuntimeError("pressure traffic reached the wrong replica")
    # Wait briefly for asynchronous delivery before any replay or rewarming
    # can generate the events we are trying to measure.
    counts = {}
    if events:
        deadline = time.monotonic() + 1
        while True:
            counts = event_delta(before, event_counts(api, env))
            delivered = all(counts.get(name, {}).get(kind, 0) > 0
                            for name in REPLICAS for kind in ("BlockStored", "BlockRemoved"))
            if delivered or time.monotonic() >= deadline:
                break
            time.sleep(.02)
    replay = kv.send(url, key, "live", conversation)
    observed = route_records(api, env, "live")
    affinity = [dict(backend=name, reason=r["route_reason"], score=r["affinity_score"])
                for name, records in observed.items() for r in records]
    for name in REPLICAS:
        cached[name].extend(probe(name))
    verify(url, env)
    passed = (all(kv.verdict(seq) == "pass" for seq in cached.values())
              and len(affinity) == 2 and "ttft_ms" in replay and "cached_prompt_tokens" in replay)
    if events:
        # A clear or a feed gap may have discarded the hint altogether.
        # Any surviving session hint must have its eviction discount.
        passed &= (delivered and
                   all(r["score"] <= .25 for r in affinity if r["reason"] == "session"))
    return dict(pressure_requests=64, events=counts, cached=cached,
                automatic_routes=affinity, replay=replay, passed=passed)


def waiting(port):
    metrics = read_local(LOCAL + str(port) + "/metrics").decode()
    metric = "vllm:num_requests_waiting"
    depth = 0
    for line in metrics.splitlines():
        if line.startswith((metric + " ", metric + "{")):
            sample = line[len(metric):]
            if sample.startswith("{"):
                sample = sample.rsplit("}", 1)[-1]
            # Prometheus permits a timestamp after the sample value.
            depth = max(depth, float(sample.split()[0]))
    return depth


def skew(url, api, env, sticky, port):
    key = env["KV_KEY_A"]
    body = prompt()
    target = REPLICAS[0] if sticky else None
    kv.send(url, key, "foreground", body, target)
    if set(routes(api, env, "foreground")) != {REPLICAS[0]}:
        raise RuntimeError("foreground did not start on gpu-a")
    stop = threading.Event()

    def load(index):
        request = dict(prompt(20), max_tokens=256, ignore_eos=True)
        while not stop.is_set():
            row = kv.send(url, key, f"background-{index}", request, REPLICAS[0])
            if row["backend"] != REPLICAS[0]:
                raise RuntimeError("load escaped gpu-a")

    with concurrent.futures.ThreadPoolExecutor(16) as pool:
        jobs = [pool.submit(load, i) for i in range(16)]
        try:
            deadline = time.monotonic() + 30
            depth = waiting(port)
            while depth < 2 and time.monotonic() < deadline:
                time.sleep(.1)
                depth = waiting(port)
            if depth < 2:
                raise RuntimeError("could not establish queue pressure on gpu-a")
            # Observe the first routing decision, then allow another sampling interval.
            kv.send(url, key, "foreground", body, target)
            time.sleep(.15)
            samples = [kv.send(url, key, "foreground", body, target) for _ in range(6)]
            history = routes(api, env, "foreground")
        finally:
            stop.set()
        for job in jobs:
            job.result()
    ok = set(history) == {REPLICAS[0]} if sticky else "spill" in history.get(REPLICAS[1], [])
    return dict(queue=depth, routes=history, metrics=kv.summarize(samples),
                passed=ok and all("ttft_ms" in r for r in samples))


def recovery(url, api, env, kill_primary):
    key = env["KV_KEY_A"]
    body = prompt()
    first = kv.send(url, key, "recovery", body, REPLICAS[0])
    if first["backend"] != REPLICAS[0] or "ttft_ms" not in first:
        raise RuntimeError("missing primary turn")
    kill_primary()
    body["messages"].extend([dict(role="assistant", content="OK"),
                             dict(role="user", content="Continue reviewing the same file.")])
    # The next request must transparently retry on B. Keep the exact prompt
    # for the repeat and the independent tenant controls on that survivor.
    retry = kv.send(url, key, "recovery", body, REPLICAS[0])
    repeat = kv.send(url, key, "recovery", body)
    other = [kv.send(url, env["KV_KEY_B"], "recovery", body, REPLICAS[1]) for _ in range(2)]
    rows = [retry, repeat, *other]
    counts = [row.get("cached_prompt_tokens") for row in rows]
    history = routes(api, env, "recovery")
    recovered = history.get(REPLICAS[1], [])
    passed = (len(recovered) == 2 and recovered[0] == "failover"
              and all("ttft_ms" in row for row in rows)
              and all(row["backend"] == REPLICAS[1] for row in other)
              and kv.verdict(counts) == "pass")
    return dict(routes=history, cached=counts, passed=passed)


def validate(args, endpoints, kill_primary):
    pressure_runs = {}
    for mode in ("prefix", "events"):
        print("Checking cache pressure", mode, flush=True)
        with gateway(args, endpoints, mode) as client:
            verify(client[0], client[2])
            pressure_runs[mode] = pressure(*client, events=mode == "events")
    pressure_runs["passed"] = all(result["passed"] for result in pressure_runs.values())
    yield "pressure", pressure_runs
    comparison = {}
    for mode in ("sticky", "skew"):
        print("Checking uneven load", mode, flush=True)
        with gateway(args, endpoints, mode) as client:
            verify(client[0], client[2])
            comparison[mode] = skew(*client, mode == "sticky", endpoints["A"])
    comparison["passed"] = all(result["passed"] for result in comparison.values())
    yield "skew", comparison
    print("Checking recovery after stopping the lab primary", flush=True)
    with gateway(args, endpoints, "recovery") as client:
        verify(client[0], client[2])
        yield "recovery", recovery(*client, kill_primary)
