# KV benchmark reliability and routing comparison

**Draft · 21 December 2026 · Based on staging `1701537`**

**Decision** — Keep KV routing experimental. First find out when ELIDA's load generator can meet a fixed schedule. Then compare the burst rule with the preceding router on the same hardware. Only the full qualification suite can establish readiness.

[Implementation plan](kv-benchmark-reliability-plan.md) · [Routing behavior](kv-cache-aware-routing.md) · [Qualification gates](kv-routing-validation-plan.md#3-qualify-or-hold)

## What the last run established

The two-H100 diagnostic ran six profiles three times, each with 32 synthetic sessions of 20 serial turns. All 11,520 requests reported timing and usage. All 36 tenant isolation sequences passed. The two traffic patterns answer different questions.

| Question | Evidence on `1701537` | Decision |
|---|---|---|
| What happens when agents send the next turn as soon as the response finishes? | Across three paired repeats, prefix routing reduced p50 time to first text by 0.77%, p95 by 21.27% and uncached tokens by 31.20%. Throughput rose 11.86%. | Keep the response-paced results. No pair met the 20% p50 target. |
| What happens at the same offered rate of 160 requests/s? | 225 of 7,680 sends missed the 5 ms tolerance. Every fixed trial had a miss. The worst was 184.76 ms late. | Exclude all 12 fixed trials. There is no valid fixed-rate comparison from this run. |
| Did the burst rule cause the change from `142ec39`? | The earlier host also had a faster round-robin baseline. On the new host the median gap between dispatches to the same replica was still 0.59 ms for prefix vs 1.55 ms for round-robin. | Test both builds under the same conditions. Balanced totals alone cannot establish smooth arrivals. |

Percentages are medians of within-repeat changes vs round-robin. The private evidence set is `06-burst-1701537`, run `20261221-191017-diag-50421a`. Its `diagnostic.json` SHA-256 is `1d9a7ca0d012b62ebff03defa9a7ccbe546777d5a32fa202cb4de75d0ead7bb6`.

**A missed send has more than one possible cause.** Round-robin repeat two accounts for 156 misses. In 52 cases the preceding turn's first text alone arrived after the next deadline plus tolerance. This lower bound uses `prior.sent_ms + prior.ttft_ms > due_ms + 5.01`, allowing for rounding. The old records lack the client completion time. The other 173 misses remain unattributed. A late previous send can propagate into later turns.

## Timing contract

Use the existing native schedule in `benchmarks/kv-cache/diagnostics.py`. A lane is the ordered list of turns assigned to one worker. Keep absolute deadlines, the adjacent-slot swap and one in-flight turn per lane. At 32 lanes the nominal 200 ms cycle gives 160 requests/s. Adjacent turn intervals can be 193.75 or 206.25 ms. Use the actual deadline of each turn.

In the original trial the worker slept until the deadline, then `kv_bench.send` encoded the JSON and constructed a request. Move that preparation ahead of the wait for fixed trials. Prepare one request per lane before the initial barrier and prepare each subsequent request after the previous stream closes. No network send before its slot. Never shift deadlines, skip late turns, overlap a conversation, spin-wait or discard startup rows. Keep response-paced and qualification behavior unchanged.

### Record one timeline per native fixed turn

Use integer nanoseconds from one client monotonic clock, relative to the common barrier origin. Round once when translating a planned offset to nanoseconds. Store client fields separately from proxy timestamps.

| Field | Meaning |
|---|---|
| `lane`, `session`, `turn` | Numeric worker, session and turn indices |
| `due_ns` | Absolute planned offset in this trial |
| `prior_done_ns` | Previous completion on this lane, including across session boundaries. Null for the first request |
| `ready_ns` | Request fully prepared. May be negative for the first turn |
| `wake_ns` | Time the wait ends, including the no-sleep path |
| `send_ns` | Immediately before the worker opens the HTTP request |
| `first_text_ns` | First nonempty streamed text delta |
| `done_ns` | After `[DONE]` and stream close, before the next request is prepared |

Retain `due_ms`, `sent_ms`, `lag_ms` and `ttft_ms` for existing consumers. TTFT is first text minus send. Also report due-to-first-text so scheduling delays are visible. Calculate completed throughput over elapsed trial time and report the planned rate separately. Never subtract a proxy wall clock from the client's monotonic clock.

**Acceptance** — For native fixed traffic require `0 ≤ send_ns − due_ns ≤ tolerance_ns`. The existing GPU limit is 5 ms and smoke limit is 20 ms. Evaluate unrounded values. Early sends, malformed timing order, overlapping turns, missing or duplicate identities and incomplete streams invalidate the trial. One late send excludes every fixed comparison using that trial. Keep the raw rows and return nonzero. Other valid pairs retain their own verdicts. Response-paced trials have no deadlines and `late = null`.

For each late send record the first boundary past `due_ns + tolerance_ns`, in this order.

| Label | Boundary crossed | Investigation |
|---|---|---|
| `prior_response` | Previous lane completion | Check previous send lag, service time and whether a serial lane can sustain the requested rate |
| `prepare` | Request ready | Check serialization, opener setup and time between turns |
| `wake` | Wait returned | Check wake-up jitter and contention across workers |
| `dispatch` | HTTP open began | Check the client work between wake-up and the send timestamp |

These labels locate where the budget ran out. They cannot identify a GPU fault. Keep the previous send lag and counts by lane and turn. Each miss belongs to exactly one bucket. Old traces without these fields get `unknown`. A client blocked by its previous turn still fails the requested rate.

### Independent check

Use the existing lab-only AIPerf 0.15.0 adapter with eight workers for a separate fixed replay. Preserve the synthetic messages, tools, per-turn destinations and session IDs. Verify all 640 identities, serial conversations and per-turn prompt counts. Record request start and end offsets. The adapter's first-send origin only measures **relative** schedule error. Require absolute relative error ≤5 ms on GPUs and label the origin explicitly. Leave unavailable native stages null. Never mix the drivers' client TTFTs or use one driver's success to rescue another's failed pair. Compare proxy dispatch gaps and upstream first-text time across clients.

## Experiment and decision rules

### 1. Demonstrate reliability locally

Run deterministic clock and stream tests, then three consecutive two-fixture repetitions at 32 lanes × 20 turns. Exercise round-robin, prefix and forced replay. Keep all attempts, including failures. Require zero native smoke misses, exact placement for forced replay, complete timing and usage, and successful tenant controls. Run the independent adapter against the same schedule on fixtures. Smoke timings cannot establish GPU performance.

### 2. Compare revisions on one approved host

Use A = `142ec39` (before the burst rule) and B = `1701537` (with the rule), built with Go 1.27.5, `CGO_ENABLED=0`, `linux/amd64` and `kv_events,kv_diagnostics`. Use one separately versioned harness, a single two-H100 80 GB host, and one model snapshot throughout. Within each stage keep the same two vLLM 0.35.0 replicas running across both builds. Restart the stack between stages and repeat the identity checks. Pin the existing image and model, verified on the host.

| Input | Pinned value |
|---|---|
| vLLM image digest | `sha256:626d4b152473e627bf5e90e91e4e37a654e9e3701c27926e89acec55a6cc3c56` |
| Qwen/Qwen2.5-7B-Instruct | `a09a35458c702b33eeacc393d103063234e8bc28` |
| `lab.agents(32, 20)` SHA-256 | `a86c9c2a2f3c5129be00924ff90bf5f5cb1e530c649a311777b554e578a3580e` |

Start each trial with a new gateway, salt secret and tenant probes on both replicas. Verify cold/warm A then cold/warm B. Fail immediately on a cross-tenant hit, missing positive control, retry, mismatched target, incomplete measurement or lost replica. Keep the existing model, health, policy, isolation and explicit routing constraints.

| Stage | Design | Measured requests |
|---|---|---:|
| Primary | Four matched rounds of native response-paced round-robin and prefix on both builds | 10,240 |
| Fixed preflight | Both builds × both fixed profiles × both drivers at 160 requests/s | 5,120 per rate |
| Fixed comparison | Four matched rounds at the accepted rate, both fixed profiles on both builds, separately for each driver | 20,480 |

The fixed profiles are round-robin and prefix. Use the native client and AIPerf as separate drivers. For the four-round stages use build order AB, BA, BA, AB. Within each build use round-robin then prefix on odd rounds and reverse on even rounds. Use the same order for each driver. Preflight results stay separate. The proposed budget is 35,840 measured requests plus probes if the first rate succeeds. Run the primary stage first so timing problems cannot erase it.

Finish the preflight group on timing misses, then stop before the fixed comparison and inspect the timelines. Abort immediately on a failed safety or integrity check. If serial completion is the only observed blocker, allow one complete new preflight at 120 requests/s (32,000/120 ms per lane), raising the maximum to 40,960 requests. Record both attempts. Client-stage or unexplained misses go back to local investigation. No tolerance changes or silent rate substitution. A fixed comparison with missing pairs stays inconclusive at that rate. Preflight passes only when all eight trials pass. If the fallback also fails, end the run.

### 3. Decide whether to tune

Report per-repeat p50/p95, completed requests/s, usage coverage, total uncached tokens, token reuse, spills, session switches, queue and prefill means, per-replica load and timing validity. Compute successive gaps from `start_us + dispatch_us` within each replica, then pool gaps. Count context group size once per context request. Retain route reasons and peak in-flight counts.

Compare prefix against round-robin **within** each build and round. For a metric `M`, report `100 × (M_prefix / M_round_robin − 1)` and the B minus A difference in percentage points. Zero denominators produce an unavailable ratio. Report individual pairs and the median of paired changes, with fewer than four valid rounds flagged incomplete. Keep driver and pacing groups separate. Use all four paired changes as the evidence for direction. A lower median alone cannot establish a consistent improvement.

- If B widens same-replica gaps and improves relative p50 in all four response-paced rounds, check for trade-offs in tail latency, throughput and uncached tokens. Report each trade-off before recommending a candidate. A better result than A can still miss the target against round-robin.
- If bursts persist, inspect how often an eligible peer has capacity before changing the three-admission, 5 ms rule. If switches raise uncached tokens, test more conservative spill eligibility. Change one variable per candidate and repeat the matched test.
- If effects reverse with order or the evidence is incomplete, hold. No new scheduling delay or production default change belongs to this work.

### 4. Qualify separately

Use the ordinary `--gpu --validate` suite on one frozen candidate. Require 60 trials, 120,000 measured requests and the existing controls. A single profile must pass all 12 paired comparisons at 1, 4, 16 and 32 workers. Require p50 ≤80% of round-robin, p95 ≤100%, throughput ≥95%, 100% first-text timing and ≥95% cached-token reporting. Preserve isolation, skew, recovery, eviction and event checks. Sticky is a reference. Never combine different profiles' wins. Keep routing opt-in if a gate fails. Isolation remains independently configurable.

## Evidence and cost controls

Use synthetic data and loopback-only endpoints. Store numeric traces, artifact hashes, full revision IDs, environment, options, order, status and exclusions privately outside Git. Never retain credentials, prompts, salts, fingerprints or raw container logs. Save incremental progress and mark interrupted runs incomplete. Remove the experiment's containers on exit. Verify the local archive against host checksums before notifying the operator that the VM can be terminated. GPU stages require separately authorized compute. No rental or production change is part of this spec.
