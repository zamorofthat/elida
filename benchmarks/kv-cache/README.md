# KV routing and isolation lab

From the repository root, run the real ELIDA proxy against two local Go fixtures.

```sh
./benchmarks/kv-cache/run.sh --smoke
```

This needs the repository Go toolchain, Python 3.10+ and Git. It builds with
`kv_events`, exercises SSE and ZMQ sockets, and runs six four-turn sessions at
one and four workers. Fixtures count words and simulate eviction notifications.
Use this to check routing and accounting. Simulated performance is unscored.

## Two-GPU run

Use a dedicated Linux host with NVIDIA GPU 0 and 1, Docker Compose v2 with GPU
support, and enough memory on **each** GPU for a full model replica and its KV
cache. Run Docker locally. Ports 18000–18001, 15557–15558, 19090 and 13000
must be free. The first run pulls images and downloads Qwen/Qwen2.5-7B-Instruct
to `~/.cache/elida-kv-lab`. Set `LAB_MODEL` to change the public chat model.
Both replicas serve it as `lab-model` with an 8192-token context.

```sh
./benchmarks/kv-cache/run.sh --gpu
```

Follow the live [Grafana dashboard](http://127.0.0.1:13000/d/elida-kv)
and [Prometheus](http://127.0.0.1:19090). Ports are loopback-only.
The local dashboard permits anonymous viewing. Compose tears down the lab
and monitoring volumes on exit. The model download and reports persist.

The default GPU workload runs 100 sessions of 20 sequential turns each with
1, 4, 16 and 32 workers, for 40,000 measured requests. Each worker replays
one conversation at a time. Each concurrency runs five profiles in order.

| Profile | Selection |
|---|---|
| baseline | Alternate replicas per request using X-Backend |
| sticky | Assign each session to one replica using X-Backend |
| affinity | ELIDA session affinity |
| prefix | Session affinity plus prefix fingerprints |
| events | Prefix profile with the KV event subscriber enabled |

A fresh ELIDA process and salt secret separate trials. Replicas stay running,
so old blocks may still consume capacity. Repeat runs before drawing conclusions.
The events trial permits fallback if events stop. Its completion alone cannot
confirm delivery of eviction events.

Before timing, each replica must serve the same fresh prompt twice for tenant
A and twice for tenant B. Both tenants must start cold and then hit. A missing
count, unexpected serving replica, cross-tenant hit or failed positive control
stops the run. The verified-backend flags in this isolated configuration are
only for running those probes. Keep them out of production configuration.

## Workloads and reports

```sh
./benchmarks/kv-cache/run.sh --smoke --sessions 100 --turns 20 --workers 1 4 16 32
./benchmarks/kv-cache/run.sh --gpu --workload /absolute/path/authorized.jsonl --workers 4 16
```

Use sanitized, authorized JSONL with one complete chat request per turn.
Relative paths resolve from this lab directory. Turns with the same session ID
are replayed in file order under a generated ID. The runner requests streamed
usage and replaces stream options.

```json
{"session_id":"demo","body":{"model":"lab-model","messages":[{"role":"user","content":"Reply OK"}],"max_tokens":8}}
```

The runner prints an ignored `results/<run>/` directory. Read `report.md` for
the comparison and `report.json` for per-session totals, replica counts,
isolation controls and route reasons. Client TTFT runs from sending the prepared
request to receiving the first text delta. Each worker reuses its own HTTP
opener. Setup happens before both the throughput and TTFT timers. Each
request still carries its own credentials, session ID and optional target.
Redirects remain disabled.

Compare the client median to the server median when investigating load
generator overhead. ELIDA measures the latter from request arrival to first
text at the proxy, in whole milliseconds. The report shows `partial` if some
server timings are missing, including when the bounded route history wraps.
The promotion checks use the client measurements. Reports predating
`client: urllib-opener-per-worker` include per-request client setup and
should be rerun before comparing latency or throughput. Missing usage is
excluded from token ratios. An interrupted report remains marked incomplete.

A GPU profile passes at a given worker count if median TTFT improves by at least
20% over round-robin, p95 does not increase and requests per second drop by at
most 5%. Every run requires all first-text timings and at least 95% cached-token
reporting. A failed check returns a nonzero status. Review individual profiles
in the report, including sticky as a comparator.

Run unit tests with `cd benchmarks/kv-cache && python3 -B test_lab.py`.
See the [routing proposal](../../docs/proposals/kv-cache-aware-routing.md).
