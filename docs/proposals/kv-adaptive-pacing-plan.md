# Adaptive KV pacing implementation plan

**Current status** — The [entry-time fix and benchmark checks](kv-pressure-pacing-review.md#local-verification) passed local verification at `c5cbdfc`. Keep production promotion on hold pending the separate GPU diagnostic and qualification.

**Goal** Decide whether pacing improves bursty agent traffic enough to justify an opt-in production change.

**Architecture** Keep the FIFO after routing and salting in the diagnostic Go binary. Use a Python replay on two replicas with unchanged prompt identities and fresh gateways. Follow the [benchmark reliability specification](kv-benchmark-reliability-spec.md). This experiment supplements the existing promotion gates.

## Constraints and review focus

The previous H100 run on `040bf20` reduced bursts from 1,328 to 609 versus unpaced prefix. Actual waits exceeded 5 ms on 907 of 3,840 closed-loop paced requests. Fixed 160 requests/s showed no latency benefit. The new hypothesis is that bypassing sparse arrivals and reserving 1.5 ms for scheduler delay reduces these costs.

Check sparse traffic at the exact window boundary, canceled waiters, independence of replicas, late controls and misleading pooled results across loads. Keep retries, tenant isolation, routing policy and production defaults unchanged.

## 1. Gate the diagnostic delay by recent replica activity

- [x] In `internal/proxy/kv_pacing_test.go` expect simultaneous releases at 0, 0, 2, 3.5 and 3.5 ms. Check cancellation at the head and in the middle, and immediate release when the oldest of two releases is 5 ms old.
- [x] Run `go test -tags kv_events,kv_diagnostics ./internal/proxy -run TestLabPacing` and confirm the old spacing fails.
- [x] In `internal/proxy/kv_pacing.go` update `labPacer.wait` to space the third and later requests by 2 ms only when two releases occurred in the last 5 ms. Use the existing queue and cap each target at entry plus 3.5 ms. Only successful releases update history.
- [x] Repeat with the race detector. Record actual delays above 5 ms separately from planned waits. Keep the original comparison reproducible at commit `040bf20`.

## 2. Test each concurrency level separately

- [x] In `benchmarks/kv-cache/test_pacing.py` first demonstrate missing 8/16/32 worker coverage and rejection of planned waits above 3,500 µs. Check threshold boundaries and missing comparisons.
- [x] In `benchmarks/kv-cache/pacing.py` extend `matrix()` and `report()`. Run all six orderings of round-robin, prefix and adaptive prefix at each worker count. Keep one 32-lane fixed 160 requests/s control. Save paired median changes by load and gate each load separately.
- [x] Run `python3 -B -m unittest discover -s benchmarks/kv-cache`, `go test ./...` and `make check`. Update `benchmarks/kv-cache/README.md` and commit locally.
- [x] Run `./benchmarks/kv-cache/run.sh --smoke --pacing --fixture-delay`. Verify 57 trials × 640 requests, 456 probes, hashes, late sends and timing evidence. Package the tested Linux binary and harness with checksums.

### Local rehearsal on December 22

All 36,480 simulated requests and 456 probes passed integrity checks. No fixed sends were late. Of 12,160 requests on the adaptive profile, none waited over 5 ms and the maximum observed wait was 4.233 ms. Relative to prefix routing, bursts dropped from 655 to 528 at 8 workers, 1,827 to 1,107 at 16 and 2,283 to 1,717 at 32.

All three loads missed the throughput target against round-robin. The fixed-delay fixture cannot measure GPU prefill savings. Hold promotion pending GPU evidence.

## 3. GPU decision and rollout

- [x] On a newly confirmed idle pair of H100 80 GB GPUs, verify hashes, pinned vLLM and Qwen snapshot and loopback bindings. Run the same matrix with `--gpu --pacing`. Save numeric traces, utilization and checksums locally. Exclude raw container logs and secrets. Verify teardown.
- [ ] Require zero cross-tenant hits with positive same-tenant controls, complete telemetry and no late fixed sends. At each concurrency require paired median changes versus round-robin of at least 30% fewer uncached tokens, at least 10% higher throughput, lower median TTFT and no p95 regression. Inspect individual rounds, actual waits above 5 ms, comparison with prefix and the fixed control before deciding. A simulation cannot qualify.
- [ ] If the screen supports further work, port the candidate behind a disabled-by-default configuration in a separate change. Add metrics, dashboard, rollback and failover/isolation tests. Verify the qualification runner actually enables that candidate. Freeze it and run the [existing qualification gates](kv-routing-validation-plan.md#3-qualify-or-hold) before recommending promotion. Otherwise retain diagnostics and document failed criteria.


## GPU result and next experiment

On December 22, commit `7b92b76` completed 57 trials on two H100 80 GB
GPUs. All 456 isolation probes passed, with no late fixed sends.
The table gives the median of six paired changes against round-robin.
Negative latency and token changes are improvements.

| Workers | Median TTFT | P95 TTFT | Throughput | Uncached tokens | Screen |
|---|---:|---:|---:|---:|---|
| 8 | −1.09% | −22.71% | +6.38% | −37.18% | Missed throughput |
| 16 | −7.93% | −10.97% | +10.49% | −37.80% | Met |
| 32 | +0.28% | −14.62% | +7.56% | −31.67% | Missed median and throughput |

**Hold promotion.** At 32 workers, pacing reduced bursts relative to
ordinary prefix routing from 1,727 to 1,127, while round-robin saw 844.
At 8 workers both prefix profiles saw just two bursts. Adding pacing
increased median and p95 latency in all six low-load comparisons with
unpaced prefix. Removing this cost alone may still miss the throughput goal.

### Two long waits

Both occurred in round 16, on first turns in different replica queues.
Both planned 3.5 ms waits. Actual waits were 15.243 and 15.967 ms,
with releases 93 µs apart on the proxy clock. Five other first turns
spent 13.58–15.04 ms before entering pacing, during the same interval.
This is consistent with a shared proxy delay. There is no runtime trace
to identify its cause. Both overruns happened before upstream dispatch.

### Candidate for local testing

For each timed request, reconstruct earlier dispatches on its replica
that had not finished at queue entry, using proxy timestamps. Among the
165 planned waits at 8 workers, 164 had fewer than four such requests.
The same filter would have excluded 74 of 926 at 16 workers and 59 of
2,059 at 32 workers on those recorded arrivals. This retrospective count
cannot predict changed arrival times.

Test a minimum of four active prior releases at entry, preserving the
existing FIFO, 2 ms spacing and 3.5 ms planned cap. Measure queue
handoff, timer arm and wake separately. Check cancellation, completion
and retry accounting before another hardware test. Keep the diagnostic
disabled in production and report fixed-rate results separately.

### Four-active-request rehearsal

Two local simulations each completed 36,480 requests and 456 isolation
probes. At 32 workers, follow-up bursts fell from 2,331 to 1,686 in
the delayed fixture and from 533 to 352 in the fast fixture versus
unpaced prefix. Neither simulation met the throughput target at any load.

One delayed-fixture request took 8.118 ms to release. It reached the
head in 1 µs and the timer was observed 6.567 ms after its target.
The Go test suite ran concurrently during the early delayed trials.
No fast-fixture waits exceeded 5 ms. Neither observation explains the
earlier GPU event. Keep the candidate diagnostic-only. Repeat on the
same hardware class before drawing conclusions about inference latency.
