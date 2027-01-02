# KV pacing review and next-run plan

**December 22, 2026 — Local verification complete. Hold production promotion.**
The [verified candidate](#local-verification) is ready for a separately authorized hardware diagnostic.
This is a review of `040bf20`, `7b92b76` and `5398691` on `test/kv-arrival-pacing`,
based on staging `abbd902`. The original [experiment plan and results](kv-adaptive-pacing-plan.md)
and [benchmark reliability specification](kv-benchmark-reliability-spec.md) remain in effect.

**Goal** Determine whether requiring four active requests removes low-load delay
while retaining the benefit of pacing at higher loads. Use the existing Go
diagnostic build and Python harness. Keep production routing, cache salting,
health checks, retry selection and default settings unchanged.

## Findings on the reviewed revision

### 1. A queued request can count a release that happened after it entered

The pacer in `internal/proxy/kv_pacing.go` (lines 38–75) samples active requests on entry.
It checks the last two releases only after FIFO handoff. The expression
`entry.Sub(p.previous) < labWindow` accepts negative ages and the last release
can also be newer than entry. This mixes two different times in the eligibility
decision. Reading the latest release at handoff is useful for **spacing**.
It can change **eligibility** too.

A deterministic Go test with `testing/synctest` reproduced the following
sequence on one replica, with no completions. All times are milliseconds
from the same origin.

| Request | Entry | FIFO head | Observed release | Release under entry-time eligibility |
|---|---:|---:|---:|---:|
| 1–4 | 0 | 0 | 0 | 0 |
| 5 | 4.50 | 4.50 | 4.50 | 4.50 |
| 6 | 4.75 | 4.75 | 6.50 | 6.50 |
| 7 | 5.50 | 6.50 | 8.50 | 6.50 |

Only request 5 released in the five milliseconds preceding request 7's
entry. Request 7 correctly waited in line for 1 ms, then unnecessarily
armed a 2 ms timer under the entry-time interpretation. In the delayed
fixture, 25 armed timers had fewer than two prior releases even after
expanding both ends of the 5 ms window by 10 µs. Those counts use reconstructed
proxy timestamps. The deterministic test establishes the behavior directly.
This finding does not explain the earlier simultaneous GPU overruns.

### 2. Impossible traces can pass validation

`pacing_stats` in `benchmarks/kv-cache/pacing.py` (lines 47–80) checks contiguous
release numbers and per-row timestamps. It accepts the `row()` fixture in `benchmarks/kv-cache/test_pacing.py`
with release order 1, four requests already released and active, and a
3.5 ms target delay. That state is impossible in a fresh queue with complete
evidence. A zero-active trace with no delays can also look like successful
low-load bypass unless the test exercises known pressure. The tagged proxy and targeted race tests and both Python suites passed
during review. The negative example above was accepted too.

### 3. The comparison answers two different questions

The report in `benchmarks/kv-cache/pacing.py` (lines 104–139) summarizes six paired
changes against round-robin. It gives individual comparisons against unpaced
prefix. The latter isolates the incremental effect of pacing. Neither
comparison measures the change from the earlier pacing algorithm on the
same host. Also, `benchmarks/kv-cache/diagnostics.py` (lines 349–354)
keeps rounded requests/s but omits elapsed trial time from the trace.
That prevents independent reconstruction of the exact throughput denominator.

## Evidence checked

The last GPU archive and its binary hash match **`7b92b76`**. The four-active
candidate **`5398691`** has two local simulations only. Across the 57 GPU
trials, I verified 36,480 unique trial/session/turn combinations, the 456 probe
outcomes, all trace digests, latency percentiles and uncached token totals. The table uses
the median of six within-round percentage changes from the GPU run.
Negative latency changes are improvements. Throughput uses the stored rates.

| Workers | Prefix vs round-robin throughput | Paced vs round-robin throughput | Paced vs prefix p50 | Paced vs prefix p95 | Rounds with better p50 vs prefix |
|---|---:|---:|---:|---:|---:|
| 8 | +6.76% | +6.38% | +1.20% | +3.90% | 0/6 |
| 16 | +4.39% | +10.49% | −12.84% | −7.97% | 5/6 |
| 32 | +4.91% | +7.56% | −9.65% | −2.47% | 6/6 |

At 8 workers, even the best unpaced prefix round gained only 7.86%
throughput against round-robin. Removing low-load delay alone may leave
the 10% throughput target out of reach. At 32 workers, pacing beat prefix
on p50 in all six rounds but beat round-robin in only three. The 16-worker
result passed the exploratory screen. No load established readiness for
the separate production qualification suite.

## Execution order

### 1. Freeze eligibility at entry in the diagnostic build

- [x] Add `TestLabPacingEntryWindow` in `internal/proxy/kv_pacing_test.go`.
  Enqueue each request in a goroutine, call `synctest.Wait()` after each
  enqueue and advance fake time as shown above. Assert request 7 reaches
  the head at 6,500 µs, skips its timer and releases at 6,500 µs. Confirm
  the current code fails. Keep tests for age exactly 5 ms, canceled head
  and middle waiters, independent replicas, completions and retries.
- [x] In `labPacer.wait(ctx, start, tr) error`, capture the active count,
  timestamp and two most recent releases together at FIFO insertion.
  Synchronize release publication with this snapshot. Only two releases
  aged from zero up to, but excluding, 5 ms and at least four active prior
  requests permit a timer. Count simultaneous earlier releases. At handoff,
  use the latest release to set the 2 ms gap, retaining the 3.5 ms cap from
  arrival. Include lock contention in measured wait. Never hold a lock
  while waiting. Record the sampled release count and eligibility in
  `internal/proxy/kv_lab.go`. Update the lab instructions in `benchmarks/kv-cache/README.md`.
- [x] Run the focused race test below. Require all five repetitions to pass.
  Run `make check` before committing Go changes. Suggested subject
  `test(bench): sample KV pacing eligibility at queue entry`.

```sh
go test -race -count=5 -tags kv_events,kv_diagnostics ./internal/proxy -run 'TestLabPacing|TestKV|TestFailover'
```

### 2. Make a false pass reproducible and reject it

- [x] In `benchmarks/kv-cache/test_pacing.py`, build a valid history before
  each synthetic delayed row. Demonstrate rejection of an impossible first
  release, active count greater than prior releases, an ineligible positive
  target, missing markers, a timer on a control and duplicate order. Include
  a valid queue-only wait whose target has expired and a timer that wakes late.
- [x] In `pacing_stats(rows, enabled)`, check per-replica invariants including
  `0 <= active < order`. Validate snapshot eligibility separately from timer
  use. Report planned delays, timers actually armed, queue-only waits and
  actual waits over 5 ms. Preserve unattributed overruns. Emit paired summaries
  for both controls with per-round direction counts and separate fixed results.
- [x] Persist the measured elapsed seconds in the hashed trace in
  `diagnostics.trial`. Recompute throughput before rounding and verify all
  six pairs per load. Reject missing or duplicate pairs. A missed fixed send
  invalidates affected comparisons. Keep partial evidence and distinguish
  run completion, target attainment and production qualification.
- [x] Run both Python suites below. Commit the harness separately as
  `test(bench): validate KV release history and paired metrics`.

```sh
python3 -B -m unittest discover -s benchmarks/kv-cache
python3 -B -m unittest discover -s scripts -p test_kv_bench.py
```

### 3. Rehearse locally before spending

- [x] Finish `go test -count=1 ./...`, `make check` and the strict docs
  build before timing either fixture. Run the commands below serially on
  an otherwise idle machine. Retain failed attempts.
- [x] For each fixture require 57 trials, 36,480 unique trial/session/turn
  combinations, 456 successful probes, complete timing and usage, one
  attempt per request, no late fixed sends and no eligibility violations.
  Confirm the loaded path actually arms timers. Investigate each wait over
  5 ms using entry, head, arm, wake, release and dispatch markers.
  Fixture speed cannot establish GPU benefit.
- [x] Freeze one reviewed revision and build a fresh Linux amd64 bundle
  with `CGO_ENABLED=0` and tags `kv_events,kv_diagnostics`. Verify the
  extracted binary and harness against the commit and SHA-256 manifests.

```sh
./benchmarks/kv-cache/run.sh --smoke --pacing --fixture-delay
./benchmarks/kv-cache/run.sh --smoke --pacing
```

### Local verification

Commit `13dc501` freezes the eligibility decision at insertion. The regression
case now releases request 7 at 6.50 ms with no timer. Commit `c5cbdfc`
adds cross-request validation, full-precision throughput and paired reports.
The Linux bundle is frozen at `c5cbdfc3ea0a3687dc4e6a8c16dc138de2f96362`.
Its extracted program matched a separate build byte for byte.

The uncached Go suite passed in 24 packages. The tagged proxy tests,
five targeted race runs, 61 Python tests and strict documentation build
passed before serial simulations. Each fixture completed 57 trials,
36,480 measured requests and 456 probes with no late fixed sends.
Independent checks verified trace hashes, timing, turn identities, entry
eligibility, release targets, throughput from elapsed seconds and paired
changes against both controls. Neither fixed-rate paced trial armed a timer.

Across 24,320 paced requests the longest observed wait was 4.439 ms.
No wait exceeded 5 ms. This is an observation on one local host. The
planned cap remains 3.5 ms and scheduling can delay release further.
The previous GPU overruns remain unexplained.

| Fixture | Workers | Prefix bursts | Paced bursts | Timers armed | Paced p50 vs prefix | Paced p95 vs prefix |
|---|---:|---:|---:|---:|---:|---:|
| Delayed | 8 | 738 | 843 | 145 | +0.30% | +0.64% |
| Delayed | 16 | 1,861 | 1,191 | 1,760 | +0.36% | +1.82% |
| Delayed | 32 | 2,388 | 2,006 | 2,716 | +0.85% | −0.78% |
| Fast | 8 | 235 | 208 | 13 | +1.58% | +1.07% |
| Fast | 16 | 629 | 464 | 241 | +0.21% | +5.65% |
| Fast | 32 | 555 | 416 | 172 | +2.04% | +4.46% |

Counts cover six closed-loop rounds per load. Percentages are medians
of paired changes. Both fixtures missed the throughput target against
round-robin at every load. At eight workers the delayed fixture saw more
bursts with pacing. Neither fixture simulates GPU prefill savings.
Retain the existing targets and check low-load latency explicitly.

### 4. Decide whether to run on hardware

- [ ] After local checks, use a separately authorized idle two-H100 80 GB
  host. Verify the pinned image, model snapshot and six loopback bindings.
  Run the frozen diagnostic via `pacing.py --gpu --pacing --bin-dir /path/to/bin`.
  Compare round-robin, unpaced prefix and the candidate in all six orders
  at each of 8, 16 and 32 workers. Keep the 160 requests/s control separate.
  A claim about improvement over `7b92b76` would require a matched rerun
  of that algorithm on the same host. Do not infer it from separate rentals.
- [ ] Preserve the original screen at **each** load against round-robin.
  Require at least 30% fewer uncached tokens, at least 10% more throughput,
  lower p50 and no higher p95. Also report whether pacing still hurts
  low-load latency or loses the 16/32-worker gains versus unpaced prefix.
  Flag reversals by ordering. Keep routing experimental on any miss.
- [ ] Verify isolation, coverage, zero late fixed sends at the 5 ms GPU
  tolerance, private archive checksums and container teardown. Keep only
  numeric traces, environment metadata and hashes. Release compute promptly.
- [ ] Only after a successful screen, review a disabled-by-default production
  implementation. Verify the qualification runner exercises that exact
  candidate. Today's `--gpu --validate` omits `kv_diagnostics` and cannot
  qualify this pacer. Follow the [separate 60-trial gate](kv-routing-validation-plan.md#3-qualify-or-hold)
  on one frozen candidate across 12 pairs at 1, 4, 16 and 32 workers.
  Require p50 at most 80% of round-robin, no higher p95, throughput at
  least 95%, full timing, at least 95% usage reporting and all required
  isolation, overload, recovery and cache checks.
