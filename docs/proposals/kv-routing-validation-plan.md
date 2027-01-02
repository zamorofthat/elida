# KV routing validation implementation plan

**Current follow-up** — [Benchmark reliability spec](kv-benchmark-reliability-spec.md) · [Implementation plan](kv-benchmark-reliability-plan.md). The local rehearsal checks the drivers. A matched GPU run still requires approval.

**Goal** — Verify that shared prefixes use available replicas and slow turns spill under pressure. Keep KV routing experimental until one profile passes the full GPU benchmark.

**Architecture** — ELIDA scores eligible replicas using session history, per-replica prefix hints and independent load samples. vLLM owns the cache. The [lab](https://github.com/zamorofthat/elida/blob/staging/benchmarks/kv-cache/README.md) runs real ELIDA against either two local fixtures or two GPU replicas.

**Tech stack** — Go 1.27.5, Python 3.10+, Docker Compose, two H100 80 GB GPUs and vLLM v0.35.0 for hardware qualification.

**Spec** — [KV routing and isolation](kv-cache-aware-routing.md). Track each step below against one candidate commit.

## Baseline and decision

The two-H100 run on `48b61fe` used Qwen2.5-7B-Instruct, seed 42 and the agent workload. All 120,000 measured requests reported first text and token counts. All 120 isolation sequences passed. Eviction and replica loss passed. No candidate met the 20% latency target in any of its 12 trials.

| Observed problem | Local reproduction | Check after the change |
|---|---|---|
| Eight waiting on A, threshold two, all eight foreground turns stayed on A | Delaying queued fixture replies by 400 ms outlasts the 300 ms sample lifetime | A records the initial turn. B records a spill and six session turns. |
| At four workers B served 1,920 of 2,000 prefix requests in each repeat | Both replicas hold the same prefix, but the last finisher gets all 100 new sessions | Four simultaneous requests split evenly when both copies are equally warm and healthy. |
| At 32 workers median first text rose despite higher throughput | Local fixture timing cannot measure this | Compare p50 and p95, queue and per-replica session counts on real hardware. |

## Global constraints

- Keep health, model, context, terms and cache domains ahead of affinity. Preserve explicit destinations and isolation during fallback.
- Keep the per-process LRU cap. Each replica copy costs one entry. Retain neither prompt text nor tokens in the index.
- Use synthetic data, separate tenant credentials and loopback endpoints. Keep raw reports and credentials out of Git.
- Keep all promotion gates unchanged. A smoke pass checks behavior only. A short GPU diagnostic cannot qualify a build.

## Review focus

1. Slow requests must not prevent metric refresh or hold the routing lock during HTTP.
2. A stalled scrape must stop on shutdown. Expired samples must fall back to local pressure.
3. Explicit requests must consume capacity only while in flight.
4. An idle replica can learn a busy prefix without breaking an existing session pin.
5. A restart, failed response or ineligible replica must not erase a valid peer or create a false spill.

## 1. Fix and reproduce locally

- [x] In `internal/proxy/kv_metrics.go` and `proxy.go`, sample each configured KV endpoint independently, cancel on shutdown and count explicit chat requests. Verify `TestKVSlowTurnRefreshesLoad`, `TestKVScrapeShutdown`, `TestKVPressureRefresh` and `TestKVExplicitLoadSpillsAndReleases`.
- [x] In `internal/proxy/kv.go` and `kv_prefix.go`, score each replica's longest matching prefix. Preserve the latest successful placement for equal scores and one pin per session. Verify the three `TestKVSharedPrefix` cases, `TestKVSpillRefreshesPrefixOnlyOnSuccess` and `TestKVFilteredHintsFallBackToEligiblePrefix`.
- [x] In `benchmarks/kv-cache/fixture.go`, delay the queued foreground response past the sample lifetime. Run the same fixture against the baseline and the candidate. Confirm the baseline fails the overload check and the candidate passes.
- [ ] On each candidate run the following from the repository root. Require green builds and tests, complete simulated trials, successful stress checks and no recurrence of single-replica concentration at four workers. Inspect each prefix trial's `backends` in `report.json`.

```sh
make check
go test -race ./...
go test -race -tags kv_events ./internal/proxy -run '^TestKV' -count=10
python3 -B -m unittest discover -s scripts -p test_kv_bench.py
python3 -B -m unittest discover -s benchmarks/kv-cache
./benchmarks/kv-cache/run.sh --smoke --validate --sessions 100 --turns 20 --workers 1 4 16 32
```

## 2. Diagnose on the next approved GPU host

- [ ] Record the commit, binary checksum, driver, model snapshot, vLLM image digest and workload hash. Match the baseline and check that monitoring files are readable inside the containers. Confirm both GPUs are idle and all six published ports bind to loopback.
- [ ] Run `./benchmarks/kv-cache/run.sh --gpu --validate --repeats 1 --workers 4 32`. This measures 20,000 requests plus probes. Stop for investigation if isolation fails, the foreground stays on A, or prefix traffic again collapses onto one replica.
- [ ] Compare each profile to its paired round-robin trial and the sticky reference. Inspect `backends`, `by_reason`, client and server TTFT, and per-replica waiting requests and KV usage in Prometheus. Save the metrics before Compose cleanup. At 32 workers check whether active requests reflect queued work or ongoing decoding before changing queue weights.
- [ ] If overload still fails, add a decision-time trace in `internal/proxy/kv_metrics.go` and `kv.go` for sample age, waiting count, in-flight count and selected replica. Cover missing and expired samples in `kv_balance_test.go`. Never record prompts, salts or fingerprints. Reproduce before tuning.

### Follow-up on synchronized session turns

On `142ec39`, the 32-worker prefix trace sent all 608 follow-up turns to
their session pins. Replaying its synthetic prompts and fixed destinations
on two H100s at 120 requests/s isolated arrival spacing. With eight AIPerf
workers and no missed deadlines, median first token was 52.85 vs 26.59 ms
and 49.32 vs 26.70 ms for clustered vs evenly spaced arrivals. All four
trials reported 88,310 uncached tokens each. The one-worker pairs missed
first-turn deadlines and were excluded. These results motivate the burst
rule. They predate the routing change.

- [x] Run the original response-paced profiles on the same GPU type and
  model with `./benchmarks/kv-cache/run.sh --gpu --diagnose --sessions 32 --turns 20 --workers 32 --repeats 3`.
  Compare `closed-prefix` with `closed-baseline`. Use the previous host only as historical context.
  Compute gaps between successive `start_us + dispatch_us` values within
  each replica. Check spill counts, uncached tokens, p50, p95 and throughput.
  Forced destinations bypass the new rule. Keep the full qualification
  gates below even if the diagnostic improves.

**Outcome on `1701537`** — All 11,520 requests reported timing and usage.
The three response-paced pairs showed a median 0.77% p50 improvement vs
round-robin. None reached 20%. All 12 fixed trials missed deadlines, so
their comparisons were excluded. The [new spec](kv-benchmark-reliability-spec.md)
defines the same-host test needed to distinguish build effects from changes
in baseline performance. Routing remains experimental.

### Matched two-H100 diagnostic on 21 December 2026

The harness on `3bc5300` compared `142ec39` (A) and `1701537` (B) on the
same host. All 35,840 requests reported timing and usage. All 112 tenant
sequences passed. The private evidence set is `08-matched-3bc5300`.
Each entry below is the median percentage change relative to round-robin
within the same build and round. Negative latency and token changes are
improvements.

| Native traffic | Build | p50 | p95 | Uncached tokens | Requests/s |
|---|---|---:|---:|---:|---:|
| Response-paced | A | +0.54% | −19.34% | −35.97% | +11.45% |
| Response-paced | B | −1.89% | −14.16% | −27.29% | +7.91% |
| 160 requests/s | A | −9.59% | −13.56% | −41.38% | +0.18% |
| 160 requests/s | B | −9.77% | −12.41% | −41.38% | +0.11% |

Native fixed traffic met every deadline within 5 ms. AIPerf missed 11
sends in three baseline trials, leaving two complete rounds. Hold the
independent comparison. Neither native profile reached the 20% p50 target.

Across four response-paced prefix trials, A had zero session switches.
B had 102, all labeled spill. Switched follow-up turns averaged 644
uncached tokens versus 138 on turns that stayed pinned. The trace does
not distinguish burst spills from threshold spills or capture exact
decision-time load. Neither build switched in fixed prefix trials.

The next candidate reserves one unit of peer pressure before a burst
spill. Keep the three-admission window, overload scoring and qualification
gates unchanged. Repeat matched trials against B with fresh pinned build
IDs. Check switches, token reuse, tail latency and throughput together.
Keep routing experimental until the full qualification passes.

## 3. Qualify or hold

- [ ] If the diagnostic supports proceeding, run `./benchmarks/kv-cache/run.sh --gpu --validate` on the same build. Require 60 completed trials with three shuffled repeats at 1, 4, 16 and 32 workers. Compare the same candidate across all 12 pairs.
- [ ] Require p50 TTFT at most 80% of round-robin, p95 no higher, throughput at least 95%, 100% timing and at least 95% cached-token reporting. Verify each replica's cold and warm tenant controls, overload and failover. Prefix and events must pass their own eviction checks. Events must demonstrate delivery on serving replicas.
- [ ] Archive `report.json`, `report.md` and environment metadata privately. Confirm teardown and release rented GPUs. Record the commit and outcome here. If any required check fails, keep routing opt-in. Disable routing independently of isolation for rollback.
