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

## Diagnosing the 32-worker latency regression

For the deadline misses on `1701537`, see the
[benchmark reliability spec](../../docs/proposals/kv-benchmark-reliability-spec.md)
and [implementation plan](../../docs/proposals/kv-benchmark-reliability-plan.md).
See [matched revisions](#matched-revisions-on-one-host) for the paired runner.

Run the controls on local fixtures before renting hardware. This mode builds
ELIDA with the additional `kv_diagnostics` tag and can never grant promotion.
The normal and `kv_events` binaries omit the diagnostic clocks and trace output.

```sh
./benchmarks/kv-cache/run.sh --smoke --diagnose --cache-control
```

For a first GPU test use the same two H100 replicas as the original run.
Check a short pilot before running the matrix. These commands require a
dedicated GPU host and consume paid GPU time on a rented instance.

```sh
# 6,400 requests, one repeat, including two additional stack starts
./benchmarks/kv-cache/run.sh --gpu --diagnose --cache-control --workers 32 --sessions 32 --turns 20 --repeats 1
# 300,000 requests across 4, 8, 16, 32 and 64 workers, three repeats each
./benchmarks/kv-cache/run.sh --gpu --diagnose --cache-control
```

The diagnostic uses the generated agent workload and randomizes trial order
within each worker count and repeat. Every trial has a fresh gateway and salt.
The prefix trial always precedes its forced replay. Replicas stay up within
a phase, so capacity and warm-up can drift. Keep the image, model revision,
hardware and settings fixed. Reproduce the result at two replicas before
changing the replica count.

| Comparison | What it tests |
|---|---|
| closed-prefix vs closed-baseline | Reproduce the original response-paced experiment. Each worker immediately starts its next turn after the stream ends. |
| prefix vs baseline | Repeat with the same planned arrival times across profiles. Baseline alternates destinations in scheduled order. |
| sticky vs baseline | Check whether session pinning alone changes latency with KV routing disabled. |
| prefix vs forced | Force the recorded destination of each session and turn via X-Backend with KV routing disabled. Check decision and dispatch times for proxy cost. |
| forced vs baseline | Compare the two placement patterns with KV routing disabled for both. |
| cache on, off, restored | With `--cache-control`, repeat baseline and forced placement on two fresh stacks. Look for the gap to disappear with caching disabled and return after restoration. |

A worker sends one request per cycle on average, staggering workers and
alternating adjacent slots to avoid turning round-robin into sticky routing.
At the GPU default `--interval-ms 200`, 32 busy workers offer 160 requests/s.
This is a target rate. Sessions are serial and the final wave can be partial.
Compare actual dispatch rates and peak concurrency with the closed trials.
Use the same interval for every profile in a comparison. If the host cannot
keep up, increase the interval and repeat the entire group. Any request
over `--tolerance-ms` late (5 ms GPU, 20 ms smoke) excludes that trial from
fixed comparisons and makes the run exit nonzero. Inspect actual send times
before attributing a gap to pacing. A lower offered load alone can reduce it.

The output folder contains `diagnostic.md`, `diagnostic.json` and a JSON
trace per trial. Request records contain numeric session and turn indices,
planned and actual send offsets, client time to first text and timings in
microseconds from the proxy's request timer. Decision measures chooseKV.
Dispatch includes earlier proxy work and cache salting. Upstream includes
the transport and stream parsing until the first text delta. Peak in-flight
counts overlapping dispatch-to-completion intervals. The report omits bodies,
keys, salts, prefix hashes and raw logs.

On GPUs, the runner samples per-replica running and waiting requests and KV
usage about every 100 ms. It computes mean queue, prefill and first-token
times from [vLLM histogram deltas](https://docs.vllm.ai/en/v0.35.0/usage/metrics/)
and collects [iteration details](https://docs.vllm.ai/en/v0.35.0/configuration/engine_args/)
from timestamped Docker logs. Batch size counts context and generation
requests. GPU elapsed time is optional. These backend measurements apply
to a trial and replica. They cannot identify a single request's GPU time.
Keep the extra logging consistent across profiles. Validate any fix again
with the regular `--gpu --validate` gate.

A missing proxy trace, retry, destination mismatch, missing usage or
incomplete backend measurement aborts the run. Cache-off probes require
explicit zero hits for both tenants. Enabled phases retain the full cold,
warm and cross-tenant checks. A slower median by itself cannot establish
cause. Look for the same change in the relevant stage across repeats,
then reverse the intervention and reproduce the original behavior.

## Independent AIPerf replay on local fixtures

The optional [AIPerf adapter](aiperf-adapter/) exercises the real ELIDA proxy
and two loopback fixtures. Run it from the repository root on a private
development host with uv, Python 3.12 and the Go toolchain. It installs the
pinned AIPerf version in a disposable environment. The CLI receives a fresh
lab-only key in its process arguments. Never substitute production credentials.

```sh
cd benchmarks/kv-cache
export AP="$(mktemp -d)"
UV_PROJECT_ENVIRONMENT="$AP/venv" uv sync --project aiperf-adapter --python 3.12 --locked --no-editable
go build -tags kv_events,kv_diagnostics -o "$AP/elida" ../../cmd/elida
go build -tags kv_events -o "$AP/fixture" fixture.go
PYTHONPATH="$PWD" "$AP/venv/bin/python" -B aiperf-adapter/check.py
```

Rebuild any existing replay environment from scratch. AIPerf and Kaleido
depend on [orjson](https://kb.cert.org/vuls/id/691395). The locked uv project
excludes that distribution and uses [Trail of Bits’ meteorjson](https://pypi.org/project/meteorjson/)
for their `import orjson` calls. A plain pip install of the plugin skips the
replay dependencies and cannot enforce the exclusion. Both replay checks
reject an installed upstream copy even if the compatibility module hides it.
Revisit the replacement before its maintenance window ends on May 31, 2027.

The check prints aggregate JSON for 32 four-turn sessions under four profiles.
It compares response-paced and fixed-schedule prefix routing, forces the
recorded fixed destinations, then verifies round-robin placement. Compare
peak in-flight requests and actual send offsets before interpreting latency.
The check also runs 32 twenty-turn sessions under fixed round-robin,
prefix and forced replay. It requires correct per-turn word counts, exact
placement and zero scheduling misses across these three trials. The
fixtures cannot qualify a GPU profile.

The loader uses structured messages and tools. AIPerf 0.15.0's raw-payload
path dropped per-turn headers in local tests. Recheck the loader hook,
session IDs and X-Backend assignments before upgrading. Remove the temporary
directory named by `$AP` after all tests and comparisons.

## Per-replica pacing experiment

Run these controls from the repository root. Both use the real gateway
and two local fixtures. The first exercises overload. The second delays
each fixture's first text by 60 ms and completion by another 60 ms to
exercise response-paced traffic up to about 240 requests/s. Neither simulates
GPU scheduling, so use these runs to check timing and accounting only.

```sh
./benchmarks/kv-cache/run.sh --smoke --pacing
./benchmarks/kv-cache/run.sh --smoke --pacing --fixture-delay
```

On a separately approved, idle two-H100 80 GB host with the
[pinned model and image](../../docs/proposals/kv-benchmark-reliability-spec.md)
and the usual Compose prerequisites, run
`./benchmarks/kv-cache/run.sh --gpu --pacing`. Verify the six loopback
bindings and check container teardown. To use a prebuilt Linux diagnostic
binary, run `python3 -B benchmarks/kv-cache/pacing.py --gpu --pacing --bin-dir /path/to/bin`
where the directory contains `elida` built with `kv_events,kv_diagnostics`.
Check the binary and harness hashes before running.

At each of 8, 16 and 32 concurrent workers, six rounds cover all orderings
of explicit round-robin, prefix routing and prefix with adaptive pacing.
Round 19 uses 32 lanes at a fixed 160 requests/s. Each trial starts a new gateway,
verifies tenant isolation on both replicas and measures 32 sessions of
20 turns. That makes 36,480 measured requests plus 456 probes. The fixed
control uses the usual 5 ms GPU or 20 ms fixture client tolerance.

Only the paced profile sets `ELIDA_LAB_PACING=1` on the child gateway.
Only an isolated first attempt with automatic routing and a synthetic
`alice:lab-` session can wait. The queue runs after backend selection
and salting. Requests retain their destinations. In-flight counts include
waiting requests, so later decisions may differ between profiles.
Production builds have no pacer. No delay is enabled in qualification.

At FIFO insertion, the diagnostic snapshots prior releases, the number
still active, and how many of the last two releases are less than 5 ms old.
A request is eligible only with four or more active prior requests and
two recent releases. A release during the queue wait cannot change this
decision. At handoff, eligible requests target a 2 ms gap from the latest
release. The 3.5 ms cap starts at arrival before acquiring the queue lock.
It leaves 1.5 ms for scheduling. A request that skips its timer still waits
for FIFO handoff. Queued requests do not count as active. Canceled
waiters leave the FIFO without consuming a slot. Timer wake-up and scheduler
delays can exceed 5 ms. Inspect actual waits and overshoot counts separately
from client deadline misses. A completed run can contain overshoots.

Read `pacing.md` and `pacing.json` in the printed directory. Trace offsets
`pace_entry_us`, `pace_target_us`, `pace_release_us` and `dispatch_us` share
the proxy request origin. `pace_wait_ns` measures actual wait and
`pace_order` identifies release order per replica. Bursts count follow-ups
behind at least three still-active dispatches to the same replica within
5 ms. This outcome uses a different threshold from the timer decision.
Context is the mean group size experienced by a prefill. Client
time to first text includes the entire delay. The report keeps both
controls separate and excludes comparisons affected by late sends.

The diagnostic records `pace_prior`, `pace_active`, `pace_recent` (0–2)
and `pace_eligible` at insertion. Within each replica, `pace_snapshot_ns`
and `pace_release_ns` share a monotonic clock. Reconstruct arrival by
subtracting `pace_wait_ns` from `pace_release_ns`. Use the first
`pace_prior` releases for eligibility even when timestamps tie.
Never compare these nanosecond timestamps across replicas.

The diagnostic records `pace_head_us` on FIFO
handoff, `pace_arm_us` immediately before creating the timer and
`pace_wake_us` when the goroutine observes the timer. Arm and wake are
zero for a skipped timer. The JSON counters `queue_over_5ms` and
`timer_over_5ms` count waits already over 5 ms at handoff and waits
that cross 5 ms between arm and wake, respectively. Other overhead and
microsecond rounding can leave some nanosecond overshoots unattributed.
A late wake alone cannot distinguish scheduler, timer or runtime delays.

The report counts planned delays, armed timers and queue-only waits.
A queue-only request entered behind an unreleased predecessor and used
no timer. This can include a planned delay that expired in the queue.
Each hashed trace includes `elapsed_s`. Divide its request count by that
duration for the rate used in comparisons. Rounding is for display only.
The JSON keys `screen` and `vs_prefix` report closed-loop paired medians
and direction counts against round-robin and unpaced prefix respectively.
Only the former has performance targets. Fixed comparisons stay separate.

The [experiment plan](../../docs/proposals/kv-adaptive-pacing-plan.md)
sets exploratory targets against round-robin per load. Each summary uses
the median of six paired percentage changes. Inspect the unpaced prefix
comparisons and the separate fixed control for regressions. A completed
run can miss performance targets. The ordinary qualification suite does
not activate this diagnostic and cannot qualify adaptive pacing as shipped.
The earlier constant-spacing and adaptive experiments are reproducible at
`040bf20` and `7b92b76`, respectively.

## Matched revisions on one host

Run the adapter setup above first. Keep the same exported `AP` and Python
interpreter through all stages. From `benchmarks/kv-cache`, with Go 1.27.5
and full local Git history, choose a fresh private directory. The build
helper uses clean Git archives, disables cgo, and labels each binary with
its full revision. Both builds use the same Go flags apart from the label.
The manifest records hashes of the harness, workload, fixture and binaries.
Keep this directory private and outside the repository.

```sh
export PAIR="$(mktemp -d)/paired"
python3 -B pair_build.py --smoke "$PAIR"
python3 -B compare_revisions.py --smoke --manifest "$PAIR/manifest.json" --stage primary
python3 -B compare_revisions.py --smoke --manifest "$PAIR/manifest.json" --stage preflight --rate 160
```

Each invocation prints the output directory first. Check all eight
preflight trials before continuing. With exactly one preflight in this
directory, pass its report to the fixed comparison.

```sh
python3 -B compare_revisions.py --smoke --manifest "$PAIR/manifest.json" \
  --stage fixed --rate 160 --preflight "$PAIR"/*-preflight-*/comparison.json
```

The primary stage runs 16 response-paced trials. The fixed stage runs 32
trials, split evenly between native and AIPerf. Each trial measures 640
requests after tenant probes. Check `comparison.json` for the immutable
inputs, execution order, raw trace hashes, timing misses, placement and
per-round changes. Read `comparison.md` for the paired results. Missing
measurements appear as dashes. A zero baseline makes a ratio unavailable.
A partial or interrupted stage stays incomplete. Retain all attempts.

Native scheduling uses absolute deadlines. Each lane prepares one request
before the barrier and the next after stream close. The client sleeps in
steps of at most 30 ms and defers Python cyclic garbage collection during
fixed replay. Budget misses are labeled by the first late boundary
(`prior_response`, `prepare`, `wake`, `dispatch`). The eight-worker
AIPerf driver measures signed offsets relative to its first send. Either
direction counts against its absolute error budget. Unknown native phases
stay null. Compare proxy timings across drivers and keep client results
separate.

For a separately approved GPU run use a dedicated Linux amd64 host with
two idle H100 80 GB cards. Verify the [pinned inputs and host checks](../../docs/proposals/kv-benchmark-reliability-spec.md)
before starting. Repeat the commands above in a fresh directory, replacing
every `--smoke` with `--gpu`. Confirm loopback port bindings, readable
monitoring files, GPU health, the model snapshot and container teardown.
Each stage starts its own stack. Never reuse a fixture preflight on GPUs.

Stop immediately on an integrity or isolation failure. Finish a preflight
group on timing misses, inspect the evidence and stop before fixed replay.
Only if serial completion explains every miss and budget permits, run one
fresh preflight at `--rate 120`. Give the fixed command that exact report
path and rate if all eight pass. Client-side or unexplained misses require
local investigation. Never change tolerance or pool rates. Four matched
rounds are required per driver. No diagnostic can approve promotion.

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

## Import matched experiments

Use `import_experiment.py` to turn a private matched two-build GPU archive into one [experiment report](../../docs/api.md#experiment-history-experimental-opt-in). The importer runs offline with Python and the existing benchmark code. It needs no running ELIDA instance, GPU, container, credentials or network. It reads files as data and writes one JSON object to standard output.

Use a trusted review record like [the burst comparison](experiments/08-matched-3bc5300.json) or [the spare-capacity comparison](experiments/10-spill-gpu-abbd902.json). Each binds the decision to the full build revisions and SHA-256 of the original `evidence/SHA256SUMS`. Check provenance and annotations independently before using a new review. The digest detects changes relative to that review. It cannot authenticate who produced the evidence.

Run from the repository root with `ARCHIVES` pointing at the directory containing the two archived runs. Use a new private output folder.

```sh
umask 077
out=$(mktemp -d) || exit 1
for id in 08-matched-3bc5300 10-spill-gpu-abbd902; do
  python3 -B benchmarks/kv-cache/import_experiment.py \
    "${ARCHIVES:?missing private archive directory}/$id/evidence" \
    "benchmarks/kv-cache/experiments/$id.json" > "$out/$id.json" || exit 1
done
printf 'Review the two reports in %s\n' "$out"
```

Review the payloads before posting them to a private, explicitly configured control listener. Send the older report first so history lists the follow-up first.

```sh
url=http://127.0.0.1:9421/control/experiments
auth="Authorization: Bearer ${ELIDA_CI_REPORTER_KEY:?missing outcome key}"
for id in 08-matched-3bc5300 10-spill-gpu-abbd902; do
  curl -fsS -H "$auth" -H 'Content-Type: application/json' \
    --data-binary "@$out/$id.json" "$url" >/dev/null || exit 1
done
curl -fsS -H "$auth" "$url?problem_id=kv-burst-spill"
```

Only the matched GPU format with a primary run, successful preflight and fixed run at 120 or 160 requests/s is supported. The importer checks the manifest, comparison files and referenced trace digests. It checks the matrix, same host, isolation controls and complete timing and token coverage. Every trial within a stage must have the same prompt token count for each session and turn. Matching totals alone are insufficient. It recalculates switch counts, uncached tokens, p50 and p95 first-token latency, missed sends and valid rounds. Legacy traces omit elapsed time, so throughput comes from the checksum-bound report.

A and B denote the baseline and candidate revisions. Each runs both the round-robin (`baseline`) and `prefix` profiles. The five groups retain all 56 trial summaries. Each trial contains 640 requests. A missing timing schedule for response-paced traffic is `late: null`. Any late send at the 5 ms tolerance excludes the entire fixed round. Keep the affected measurements visible and withhold a four-round comparison if any round failed. Raw requests, host identifiers and trace paths stay in the archive. A recorded decision never qualifies a release.
