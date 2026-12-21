"""Replay authorized JSONL sessions, check isolated prompt reuse, or summarize session JSON."""
import argparse
import concurrent.futures
import json
import math
import os
import queue
import secrets
import sys
import threading
import time
import urllib.request
from collections import defaultdict


def summarize(rows):
    observed = [r for r in rows if r.get("cached_prompt_tokens") is not None]
    affinity = [r for r in observed if r.get("route_reason") in ("session", "prefix")]
    prompt = sum(r["prompt_tokens"] for r in observed)
    hits = sum(r["cached_prompt_tokens"] for r in observed)
    times = sorted(r["ttft_ms"] for r in rows if r.get("ttft_ms") is not None)

    def percentile(p):
        return times[math.ceil(len(times) * p) - 1] if times else None

    return dict(requests=len(rows), reported=len(observed),
                token_hit_ratio=hits / prompt if prompt else None,
                uncached_tokens=prompt - hits if prompt else None,
                affinity_accuracy=(sum(r["cached_prompt_tokens"] > 0 for r in affinity)
                                   / len(affinity) if affinity else None),
                timed=len(times), p50_ms=percentile(.5), p95_ms=percentile(.95))


def verdict(counts):
    if any(type(n) is not int or n < 0 for n in counts):
        return "inconclusive"
    cold, warm, other, control = counts
    if cold != 0 or not warm or not control:
        return "inconclusive"
    return "fail" if other > 0 else "pass"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


_worker = threading.local()


def timed_replay(sessions, workers, play):
    """Build one redirect-blocking opener per worker before measuring throughput."""
    if not sessions:
        raise ValueError("empty workload")
    count = min(workers, len(sessions))
    clients = queue.SimpleQueue()
    for _ in range(count):
        clients.put(urllib.request.build_opener(NoRedirect))

    def initialize():
        _worker.opener = clients.get_nowait()

    with concurrent.futures.ThreadPoolExecutor(count, initializer=initialize) as pool:
        start = time.monotonic()
        runs = list(pool.map(play, enumerate(sessions)))
        elapsed = time.monotonic() - start
    return runs, elapsed


def send(url, key, session, body, backend=None, *, origin=None):
    origin_ns = None if origin is None else round(origin * 1e9)
    return send_prepared(prepare(url, key, session, body, backend), origin_ns=origin_ns)


def prepare(url, key, session, body, backend=None):
    data = json.dumps(dict(body, stream=True, stream_options={"include_usage": True})).encode()
    headers = {"Content-Type": "application/json", "X-Session-ID": session}
    if key:
        headers["X-Elida-API-Key"] = key
    if backend:
        headers["X-Backend"] = backend
    return urllib.request.Request(url.rstrip("/") + "/v1/chat/completions", data, headers)


def send_prepared(req, *, origin_ns=None):
    # Isolation probes can also run on the main thread, outside replay.
    if not hasattr(_worker, "opener"):
        _worker.opener = urllib.request.build_opener(NoRedirect)
    row = {}
    start = time.monotonic_ns()
    with _worker.opener.open(req, timeout=120) as resp:
        row["backend"] = resp.headers.get("X-Elida-Serving-Backend")
        for line in resp:
            if not line.startswith(b"data:"):
                continue
            data = line[5:].strip()
            if data == b"[DONE]":
                break
            event = json.loads(data)
            if event.get("error"):
                raise RuntimeError("inference error in stream")
            if "ttft_ms" not in row and any(c.get("delta", {}).get("content") for c in event.get("choices", [])):
                first = time.monotonic_ns()
                row["ttft_ms"] = round((first - start) / 1e6, 2)
                if origin_ns is not None:
                    row["first_text_ns"] = first - origin_ns
            usage = event.get("usage") or {}
            cached = (usage.get("prompt_tokens_details") or {}).get("cached_tokens")
            prompt = usage.get("prompt_tokens")
            if type(prompt) is int and prompt > 0 and type(cached) is int and 0 <= cached <= prompt:
                row.update(prompt_tokens=prompt, cached_prompt_tokens=cached)
        else:
            raise RuntimeError("incomplete inference stream (missing [DONE])")
    if origin_ns is not None:
        row.update(done_ns=time.monotonic_ns() - origin_ns, send_ns=start - origin_ns,
                   sent_ms=round((start - origin_ns) / 1e6, 3))
    return row


def isolate(args):
    keys = [os.environ["KV_KEY_A"], os.environ["KV_KEY_B"]]
    if not all(keys) or keys[0] == keys[1]:
        raise SystemExit("two different named keys required")
    failed = False
    for replica in args.backend:
        nonce = secrets.token_hex(32)
        body = dict(model=args.model, max_tokens=8,
                    messages=[dict(role="user", content=nonce + " repeat this phrase" * 500)])
        rows = [send(args.url, key, nonce, body, replica)
                for key in (keys[0], keys[0], keys[1], keys[1])]
        counts = [row.get("cached_prompt_tokens") for row in rows]
        confirmed = all(row.get("backend") == replica for row in rows)
        status = verdict(counts) if confirmed else "inconclusive"
        print(json.dumps(dict(replica=replica, cached=counts, verdict=status)))
        failed |= status != "pass"
    return int(failed)


def report(groups):
    return {name: summarize(rows) for name, rows in groups.items()}


def replay(args):
    sessions = defaultdict(list)
    with open(args.file, encoding="utf8") as stream:
        for line in stream:
            item = json.loads(line)
            sessions[item["session_id"]].append(item["body"])
    key = os.getenv("KV_KEY_A")
    prefix = secrets.token_hex(12)

    def run(item):
        index, turns = item
        return [send(args.url, key, f"{prefix}-{index}", body) for body in turns]

    results, elapsed = timed_replay(sessions.values(), args.workers, run)
    rows = [row for group in results for row in group]
    print(json.dumps(dict(label=args.label, overall=summarize(rows),
                          requests_per_second=len(rows) / elapsed,
                          sessions=report(dict(enumerate(results))))))
    return int(not rows or not any("ttft_ms" in r for r in rows))


def records():
    data = json.load(sys.stdin)
    groups = defaultdict(list)
    dropped = 0
    for session in data["sessions"]:
        client = (session.get("metadata") or {}).get("client", "unknown")
        for backend, entry in session.get("cache_by_backend", {}).items():
            dropped += entry.get("routes_dropped", 0)
            for turn in entry.get("routes", []):
                if not 200 <= turn["status"] < 300:
                    continue
                for group in ("all", "reason/" + turn["route_reason"], "backend/" + backend,
                              "session/" + session["id"], "client/" + client,
                              "domain/" + turn.get("isolation_domain", "unknown")):
                    groups[group].append(turn)
    print(json.dumps(dict(routes_dropped=dropped, samples=report(groups))))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(required=True)
    stats = commands.add_parser("report")
    stats.set_defaults(run=lambda _: records())
    bench = commands.add_parser("replay")
    bench.add_argument("url")
    bench.add_argument("file")
    bench.add_argument("--label", required=True)
    bench.add_argument("--workers", type=int, default=1)
    bench.set_defaults(run=replay)
    check = commands.add_parser("isolate")
    check.add_argument("url")
    check.add_argument("model")
    check.add_argument("--backend", action="append", required=True)
    check.set_defaults(run=isolate)
    args = parser.parse_args()
    return args.run(args)


if __name__ == "__main__":
    sys.exit(main())
