# KV routing and isolation lab

From the repository root, run the real ELIDA proxy against two local Go fixtures.

```sh
./benchmarks/kv-cache/run.sh --smoke
```

This needs the repository Go toolchain, Python 3.10+ and Git. It builds with
`kv_events`, exercises SSE and ZMQ sockets, and runs six four-turn sessions at
one and four workers. Fixtures count words and simulate eviction notifications.
Use this to check routing and accounting. Simulated performance is unscored.

Run the complete validation flow locally with
`./benchmarks/kv-cache/run.sh --smoke --validate`. This uses disposable child
processes and needs no GPU. It checks real proxy behavior against simulated
load, eviction and replica loss.

## Two-GPU run

Use a dedicated Linux host with NVIDIA GPU 0 and 1, Docker Compose v2 with GPU
support, and enough memory on **each** GPU for a full model replica and its KV
cache. Run Docker locally. Ports 18000–18001, 15557–15558, 19090 and 13000
must be free. The first run pulls images and downloads Qwen/Qwen2.5-7B-Instruct
to `~/.cache/elida-kv-lab`. Set `LAB_MODEL` to change the public chat model.
Both replicas serve it as `lab-model` with an 8192-token context.

```sh
./benchmarks/kv-cache/run.sh --gpu --validate
```

Follow the live [Grafana dashboard](http://127.0.0.1:13000/d/elida-kv)
and [Prometheus](http://127.0.0.1:19090). Ports are loopback-only.
The local dashboard permits anonymous viewing. Compose tears down the lab
and monitoring volumes on exit. The model download and reports persist.

**Budget for 120,000 measured requests** with `--gpu --validate`, plus
isolation and fault probes. This runs 100 sessions of 20 turns across
1, 4, 16 and 32 workers. Each repeat shuffles the five profiles. The default
is three repeats and seed 42. The report records the order and seed.
Use `--repeats 1 --workers 16` for a shorter diagnostic. The plain
`--gpu` command uses the original synthetic workload for one shuffled sweep
without fault probes (40,000 requests).

The validation workload pairs conversations that share a project investigation
before pursuing different fixes. Each turn includes a growing chat history,
a tool schema and, after the first turn, a recorded call and tool result.
No tools execute. The generated workload uses synthetic data. For a real
trace, pass `--workload` with authorized JSONL that fits the model context.

| Profile | Selection |
|---|---|
| baseline | Alternate replicas per request using X-Backend |
| sticky | Assign each session to one replica using X-Backend |
| affinity | ELIDA session affinity |
| prefix | Session affinity plus prefix fingerprints |
| events | Prefix profile with the KV event subscriber enabled |

A fresh ELIDA process and salt secret separate trials. Replicas stay running,
so old blocks may still consume capacity. Each events trial checks the change
in accepted BlockStored counts from authenticated `/control/stats` for every
replica that served traffic. The counters contain no prompt or block data.

Before timing, each replica must serve the same fresh prompt twice for tenant
A and twice for tenant B. Both tenants must start cold and then hit. A missing
count, unexpected serving replica, cross-tenant hit or failed positive control
stops the run. The verified-backend flags in this isolated configuration are
only for running those probes. Keep them out of production configuration.

## Stress and recovery checks

After the timed trials, `--validate` starts a separate disposable pair.
On GPUs the Compose override caps each replica at 2 GiB of KV memory and eight
concurrent sequences. These settings only apply to this second stack.

1. Warm a unique prompt on each replica. Send 32 distinct long prompts to each,
   require fresh BlockRemoved events on both, and confirm the original prompt
   goes cold and warms again on the same replica. A separate automatically
   routed conversation spans the eviction. Check that a surviving session
   hint is discounted and compare its score with the event feed off.
   Recheck tenant isolation.
2. Generate 16 concurrent background clients on gpu-a. Confirm a queue of at
   least two requests. Record the sticky and affinity foreground timings and
   verify the warm session spills to gpu-b at a test threshold of two.
   The local fixture delays a foreground response on a busy replica by
   400 ms, longer than the 300 ms sample lifetime in this profile.
3. **The runner kills gpu-a in its own Compose project** between two turns of
   the same conversation. It requires a transparent retry on gpu-b, another
   successful turn, and separate cold and warm controls for the second tenant.
   This tests failure between turns. It does not replay a partially sent stream.

Compose removes the lab stacks on exit. Terminate a rented VM separately
after downloading the reports. A run marked incomplete has no promotion verdict.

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
excluded from token ratios. A stream that ends before `[DONE]` aborts the run
and leaves the report marked incomplete.

A GPU profile passes at a given worker count if median TTFT improves by at least
20% over round-robin, p95 does not increase and requests per second drop by at
most 5%. Every run requires all first-text timings and at least 95% cached-token
reporting. Each candidate must pass every repeat at
every worker count against its paired round-robin trial. Sticky is a reference
with timing and reporting requirements only. A performance miss by one
candidate cannot disqualify another. Shared spillover and recovery checks
apply to all candidates. Prefix and events must each pass their own eviction
test. The events profile also requires fresh store and removal signals from both replicas
during pressure, before replay begins. GPU mode
returns nonzero if no candidate qualifies, mandatory data is missing, or an
isolation or shared stress check fails. Smoke mode requires all functional
checks and never grants a performance pass. Inspect the individual verdicts
before promoting any profile.

Run unit tests with `cd benchmarks/kv-cache && python3 -B test_lab.py`.
See the [routing proposal](../../docs/proposals/kv-cache-aware-routing.md).
