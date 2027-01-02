# KV benchmark reliability implementation plan

> **For agentic workers** — Use `superpowers:executing-plans` for native execution or `superpowers:subagent-driven-development` for delegated execution when requested. Track steps with the checkboxes below.

**Goal** — Make each missed send explainable, remove avoidable client delay and measure the burst rule on matched hardware before considering another routing change.

**Architecture** — Keep the existing lab, control probes and trace join. Instrument the native client, validate it against the independent AIPerf adapter, then run both proxy revisions through one harness. Keep diagnostics and the production qualification suite separate.

**Tech stack** — Go 1.27.5, Python 3.10+ standard library, Python 3.12 for the optional AIPerf 0.15.0 environment, Docker Compose and vLLM 0.35.0.

**Spec** — [KV benchmark reliability and routing comparison](kv-benchmark-reliability-spec.md). Tasks 1–5 run locally. Task 6 requires separate approval and a dedicated GPU host.

## Global constraints

- Work from `origin/staging`. Target `staging`. Use scoped semantic commits. Run `make check` before any Go commit.
- Preserve serial turns, absolute deadlines, worker-local openers, disabled redirects, first-text semantics, required `[DONE]`, complete usage and tenant probes.
- Use 5 ms GPU and 20 ms fixture tolerances. Never increase a limit to obtain a pass. Diagnostics and simulations remain unscored.
- Keep production Go routing and `lab.gates`, `score` and `candidates` unchanged during diagnosis. Keep AIPerf out of the core binary and standard-library unit tests.
- Use synthetic requests, private numeric artifacts and loopback-only services. Keep prompts, credentials, salts and raw logs out of reports and Git. Paid runs require separate authorization.

## Review focus

| Condition | Expected behavior | Task |
|---|---|---|
| Last text precedes a slow stream close | A serial lane stays occupied through close | 1 |
| A lane moves to a different session | Previous completion still constrains the next send | 2 |
| A deadline is exceeded by 1 ns | The trial fails even if the displayed lag rounds to 5.000 ms | 2 |
| The independent driver drops a target or overlaps turns | Refuse a comparison even if aggregate totals match | 3 |
| A build is mislabeled or a round is interrupted | Retain evidence and withhold the paired verdict | 4–5 |

## File map

Paths are relative to `benchmarks/kv-cache/` unless prefixed with `scripts/` or `docs/`, which are repository-relative. Run commands from the repository root unless a step changes directory.

| Files | Responsibility |
|---|---|
| `scripts/kv_bench.py`, `scripts/test_kv_bench.py` | Request preparation and stream timing |
| `diagnostics.py`, `test_diagnostics.py` | Native scheduling, validation, trial evidence and comparisons |
| `aiperf-adapter/check.py`, new `aiperf_replay.py` and `test_aiperf_replay.py` | Optional independent fixed replay and export validation |
| New `compare_revisions.py` and `test_compare_revisions.py` | Run order, manifests, paired analysis and execution |
| `README.md` and `docs/proposals/kv-routing-validation-plan.md` | Invocation, reproducibility and decision record |

## Task 1 — Measure the whole response

**Interface** — Split `scripts/kv_bench.py` into `prepare(url, key, session, body, backend=None) -> urllib.request.Request` and `send_prepared(req, *, origin_ns=None) -> dict`. Preserve `send(..., origin=None)` as a compatible wrapper. An origin opts into the numeric timeline in the spec.

- [x] In `scripts/test_kv_bench.py` add `test_completion_includes_close` with a fake monotonic clock, a role-only delta, two text deltas, valid usage, `[DONE]` and a delayed context-manager exit. Set the origin to zero and control the clock in the fake opener.

```python
self.assertEqual(row["send_ns"], 1_000_000)
self.assertEqual(row["first_text_ns"], 3_000_000)
self.assertEqual(row["done_ns"], 9_000_000)
self.assertEqual(row["ttft_ms"], 2.0)
```

- [x] Run `python3 -B -m unittest discover -s scripts -p test_kv_bench.py`. Confirm the new test fails on the missing interface.
- [x] Move JSON encoding and header creation into `prepare`. In `send_prepared` read the clock immediately before open, on first nonempty text and after stream close. Return offsets relative to `origin_ns`. Preserve the existing non-diagnostic row shape. Never serialize the request object into a report.
- [x] Rerun the suite. Require green results including partial responses, invalid usage and opener reuse. Commit as `test(bench): capture complete client turn timings`.

## Task 2 — Fix native pacing and classify misses

**Interface** — Add `classify_send(row: dict, tolerance_ns: int) -> str | None` in `diagnostics.py`. Return the spec's first crossed boundary, `None` for on time and `unknown` only for incomplete historical timing. Raise `ValueError` on invalid new rows. Use Task 1 in the fixed branch of `trial`.

- [x] Add `test_deadline_boundary` using a valid synthetic row with `due_ns=0`. Add `test_lane_rollover` with one worker, two sessions and the first stream closing 6 ms after the next deadline. Assert `prior_response` even when callbacks after close also run late.

```python
self.assertIsNone(d.classify_send(dict(row, send_ns=5_000_000), 5_000_000))
self.assertEqual(d.classify_send(dict(row, send_ns=5_000_001), 5_000_000), "dispatch")
self.assertEqual(d.classify_send(rollover, 5_000_000), "prior_response")
```

- [x] Use `first_text_ns=8_000_000` and `done_ns=9_000_000` for both boundary cases. Add table cases for `prepare`, `wake`, early send, out-of-order fields and missing completion. Test the 193.75/206.25 ms alternation, a slow setup before the barrier, and a prior late send that cannot rebase the next deadline. Run `python3 -B -m unittest discover -s benchmarks/kv-cache -p test_diagnostics.py` and confirm failures.
- [x] Add a fixed-only setup callback to `replay_workers` to prepare one first request per lane before the barrier. Abort the barrier if setup fails. Keep the barrier's common origin in monotonic nanoseconds. In `trial` prepare subsequent requests after the last completion, wait only the remaining duration, and record the spec fields. Keep the response-paced branch free of scheduled waits.
- [x] Compute lag at full precision. Persist the per-turn label, prior lag, per-lane and per-turn counts, maximum lag, planned and achieved rates, and due-to-first-text p50/p95. Require the sum of cause counts to equal `late`. Preserve legacy display fields and flag historical missing data. Reject duplicate or missing identities before `join`.
- [x] Test `comparable` and `report` with one missed fixed pair and one good closed pair. Require a null fixed delta with reasons, a numeric closed delta and a nonzero overall exit. Ensure malformed or interrupted trials leave an incomplete report. Re-run the suite and `./benchmarks/kv-cache/run.sh --smoke --diagnose`. Commit as `fix(bench): prepare fixed requests before absolute deadlines`.

## Task 3 — Check native timing against AIPerf

**Interface** — Extract `aiperf_replay.replay(url, env, sessions, plan, assigned) -> tuple[list[list[dict]], float]` for fixed requests. Add `driver=None` as a keyword to `diagnostics.trial`. The callback replaces only the replay inside `measure`. Keep the existing native path and the adapter's closed smoke check.

- [x] In `test_aiperf_replay.py` use synthetic exported rows with `metadata.conversation_id`, `turn_index` and start/end timestamps. Test `validate_export(rows, plan, assigned)` with reversed file order. Require exact identity coverage and request duration, first-send-relative offsets, no overlap and valid token counts. Test a duplicated turn replacing another, swapped targets, early and late offsets over 5 ms, and a missing TTFT. Require invalid identities to abort and out-of-tolerance sends to exclude the trial. Check the observed target in the joined proxy trace, since the requested target alone cannot establish placement.
- [x] Run `python3 -B -m unittest discover -s benchmarks/kv-cache -p test_aiperf_replay.py`. Confirm failure before implementing the adapter.
- [x] Reuse the structured loader in `aiperf-adapter/check.py` with `--fixed-schedule --workers-max 8`, builtin tokenizer and disposable credentials. Keep the raw input and exports in a temporary directory. Set `clock_origin=first_send`, preserve signed offsets and count misses using absolute error. Confirm explicit destinations against the proxy traces after joining. Never infer missing client stages.
- [x] Run the unit suite without AIPerf. In the disposable Python 3.12 environment documented in the lab README run `PYTHONPATH="$PWD" "$AP/venv/bin/python" -B aiperf-adapter/check.py` from the lab directory. Keep the existing four profiles. Add the three fixed 32 × 20 profiles from the spec's local check. Require exact forced placement, prompt counts and zero fixture misses. Commit as `test(bench): verify independent fixed replay timing`.

## Task 4 — Define the paired experiment before running it

**Interface** — In `compare_revisions.py` add `matrix(stage: str, rate: int | None) -> list[dict]` and `compare(rows: list[dict]) -> dict`. Use `primary`, `preflight` and `fixed` stages. Each row identifies stage, driver, pacing, rate, round, build and profile. Use `None` for response-paced rate.

- [x] In `test_compare_revisions.py` pin the matrix and sign convention. Each trial has 640 requests. A synthetic metric changing from 100 to 90 in A and 100 to 80 in B must yield −10 percentage points for B minus A.

```python
self.assertEqual(len(matrix("primary", None)), 16)
self.assertEqual(len(matrix("preflight", 160)), 8)
self.assertEqual(len(matrix("fixed", 160)), 32)
self.assertEqual([r["build"] for r in matrix("primary", None)[::2]],
                 list("ABBABAAB"))
```

- [x] Add tests for crossed driver identities, missing or duplicate rows, inconsistent workload hashes, changed binaries, zero denominators, and a single late fixed trial. Confirm the new suite fails with `python3 -B -m unittest discover -s benchmarks/kv-cache -p test_compare_revisions.py`.
- [x] Generate the spec's order and run a single AB preflight round per driver. Use exact scheduled targets for fixed baselines and the existing response-paced picker for closed baselines. Compare matched pairs only. Report every exclusion, counts, individual changes and the median across complete rounds. Emit `incomplete` if fewer than four rounds remain. Never issue a promotion verdict.
- [x] From synthetic traces verify within-replica gaps, context counts weighted by prefills, token totals, session switches and spill counts. Include p50/p95, throughput, coverage, peak load and upstream, queue and prefill timings in `comparison.json` and `comparison.md`. Re-run the tests and commit as `test(bench): define matched revision comparisons`.

## Task 5 — Rehearse the runner locally

**Interface** — Add `compare_revisions.py --smoke|--gpu --manifest PATH --stage primary|preflight|fixed [--rate 160|120]`. The manifest binds A and B to full Git IDs, file paths and binary SHA-256 values, plus harness ID, workload hash, image digest, model snapshot and driver versions. Build both revisions from clean exports with identical flags. Keep binaries out of Git.

- [x] Test a manifest with swapped binaries, a missing replica, failed tenant probes and an interrupted trial. Mock `lab.replicas` and `diagnostics.trial`. Assert no launch for invalid input, cleanup on interruption, private partial results and absence of fixture credentials. Confirm these tests fail before adding the runner.
- [x] Verify hashes, distinct revisions and build labels before launch. Use one `lab.replicas(..., diagnostic=True)` context per stage. Set the trial's `bin_dir` to the matching directory containing `elida`. Reuse `lab.gateway` and `lab.verify` for every trial. Reject drift within a stage. Require a passing preflight for the same rate, host and inputs before fixed comparisons. Write status before starting and after each trial.
- [x] Document manifest generation, driver setup, exact commands and stop rules in the lab README. Run all unit tests and three consecutive `./benchmarks/kv-cache/run.sh --smoke --diagnose --sessions 32 --turns 20 --workers 32 --interval-ms 200 --repeats 1` rehearsals. Require the spec's local checks. Rehearse the independent fixed driver and the matrix on fixtures. Use native binaries on the fixture host and Linux amd64 binaries for the H100s. A fixture preflight cannot satisfy a GPU preflight. Retain failed attempts and fix the measured cause before renting GPUs.
- [x] Verify `git diff --check`, `make check` and the existing lab tests. Commit as `test(bench): rehearse paired builds with verified manifests`.

### If the local rehearsal fails

| Most frequent boundary | Next controlled check |
|---|---|
| `prior_response` | Reproduce with a delayed fixture response across a lane boundary. Verify deadlines remain absolute and the comparison is excluded. Separate inherited lag from a long stream. |
| `prepare` | Time JSON encoding and header creation separately with the same synthetic bodies. Rehearse pre-encoded immutable bytes while keeping credentials per request. |
| `wake` or `dispatch` | Replay the same deadlines against an immediate fixture, then compare per-lane lag with eight-worker AIPerf. Record host load and repeat with the same schedule on an idle host. |
| Missing or inconsistent stages | Repair instrumentation first. Never reclassify an unknown as a valid result. |

### Local rehearsal record

On 21 December 2026, initial macOS fixtures recorded seven wake misses in
7,680 scheduled sends. Capping sleeps alone left misses. A separate
instrumented replay observed a 65.8 ms cyclic collection. After deferring
collection during fixed trials, three consecutive native rehearsals
completed with zero late sends across 7,680 scheduled requests. This
observation does not establish the cause of any H100 miss.

The two-revision rehearsal then completed all 56 trials (35,840 requests).
All 40 fixed and preflight trials met the 20 ms fixture budget. Worst
absolute preflight offsets were 12.96 ms native and 2.58 ms AIPerf.
Worst fixed offsets were 11.22 ms and 5.03 ms respectively. Both drivers
exceeded 5 ms on fixtures. GPU timing and promotion remain unverified.
The explicit-route reason check was tightened after launch and checked
against all saved trials. Generate a fresh manifest for the next run.

## Task 6 — Run, decide and qualify

- [ ] On separately approved hardware verify two idle H100 80 GB devices, the pinned image and model, six loopback port mappings and readable monitoring templates. Record runtime versions, GPU health and actual execution order. Run `primary` first.
- [ ] Run `preflight` at 160 requests/s. Apply the [stop and retry rules](kv-benchmark-reliability-spec.md#experiment-and-decision-rules) before the fixed stage. Keep all rates separate and stay within the authorized budget. Never launch a fallback rate automatically.
- [ ] Independently verify per-turn assignments and usage, all controls, exclusions and reported changes from the saved traces. Check local SHA-256 manifests, confirm container teardown and notify the operator when the instance can be terminated. Report the four within-round changes, the B minus A differences and their medians. Record aggregate findings in `docs/proposals/kv-routing-validation-plan.md`.
- [ ] If the evidence supports a change, isolate one hypothesis in `internal/proxy/kv.go` or `internal/proxy/kv_metrics.go`. Reproduce it in `internal/proxy/kv_burst_test.go` before implementation. Preserve session-only behavior, explicit destinations, eligibility, isolation and successful-only pin updates. Repeat matched trials for the new candidate. Hold on mixed results.
- [ ] Only after the diagnostic review and separate approval, execute [the full qualification procedure](kv-routing-validation-plan.md#3-qualify-or-hold). Keep all 12 comparisons per candidate, the reference checks and the stress controls. Record a pass or hold with the exact revision. A diagnostic alone cannot promote routing.
