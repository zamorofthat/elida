# Agent improvement memory

**Status** — Post-1.0 proposal. Phases 1 through 4 are implemented on the feature branch as opt-in local APIs. This work does not change the release candidate.

## Purpose

When a team changes a model, tool or agent configuration, it needs to decide which earlier changes still help. A successful HTTP response tells us the request completed. A separate evaluator can tell us whether the patch passed its tests. Keep these signals distinct.

The [Self-Improvement Memory paper](https://arxiv.org/abs/2611.18856) motivates recording attempts, including failures, and their evaluation context. It does not establish that a change transfers to a particular deployment. Test each recommendation on the target workload.

## Phase 1 — Outcomes

See the [configuration and reporting example](../api.md#task-outcomes-experimental-opt-in).

[`elida eval`](../eval.md) can launch a named agent and grade it with a local executable, or grade an existing session using a scoped CI reporter. An operator can compare a previous result and optionally share its verdict, a [verifier diagnostic](../eval.md#verifier-diagnostics-and-corrections), a [structured observation](../eval.md#structured-failure-evidence) or a previously successful action. An action links a passing retry to one specific diagnosed failure. The original records must still match at recall. This is a standalone measurement. Use the paired workflow in phase 3 for comparisons that could support rollout.

A trusted runner gives each execution a fresh ID in the configured session header. The proxy adds the authenticated client namespace. Run one task attempt per session. The evaluator reads a small summary after history is saved, then reports the outcome with the exact start time it read. The runner should pass that start time along to any delayed jobs. Never reuse IDs for retries or refresh a stale timestamp to force a write.

- A task ID groups comparable attempts. An execution ID identifies one attempt. One evaluator can report once per session instance. The server derives the client and evaluator from a dedicated credential. Deployments map each named client to a single trust boundary and never reassign that identity while history exists.
- The trusted runner supplies agent, model, configuration and evaluator revisions. These are claims about the evaluated configuration. For a model change, record the actual model revision when known and discard ambiguous failover runs from model-specific comparisons.
- Keep the measured request count, token counts and session duration in SQLite. Store the evaluator's verdict, optional normalized score, failure category, cost and retry count separately. Unknown cost or score stays absent. A missing verdict is pending. An inconclusive evaluation is a recorded verdict.
- Scope reads and writes to one named client and one evaluator. Do not send the control administrator key to a CI worker. Use opaque identifiers. Exclude prompts, completions, tool arguments, arbitrary notes and secrets. Enable the API only on a protected control listener. All evaluation happens outside the inference path.
- Preserve the first result across retries, restarts and saves of the same session. A different start time invalidates the earlier attachment. Expire outcomes with their parent history. Database administrators remain trusted. A later evaluation is separate from the original SDR integrity proof.

## Phase 2 — Remember attempts

Group results by recurring problem within the same client. Give every proposed change an immutable ID linked to a baseline, candidate revision, hypothesis, predicted effect, selection criteria, workload digest, observed results and reviewer decision. Preserve rejected changes. Keep raw traces in the customer's evidence store. Only approved, sanitized references belong in the experiment record.

Start with the [matched KV experiment](kv-routing-validation-plan.md). Reconstruct the choice to reserve capacity before spilling a session. Record all workload profiles, switch counts, uncached tokens, latency and failed timing controls. Import historical evidence as a separate experiment source. Never fabricate sessions or scores to fit the phase 1 endpoint.

See the [experiment API](../api.md#experiment-history-experimental-opt-in) and [offline importer](https://github.com/zamorofthat/elida/blob/staging/benchmarks/kv-cache/README.md#import-matched-experiments). Live experiments freeze a pair of verdicts from one reporter. Matched GPU replays have a distinct source and never create sessions. The reporter supplies the reviewer decision. Both kinds share a client, evaluator and problem history.

### First case study

The two archived comparisons cover 71,680 measured requests. Each row below compares builds within its own run. Switches count all four response-paced prefix trials. The p50 column is the median change in candidate first-token latency relative to its own round-robin control, measured per round. Positive values mean slower responses.

| Attempt | Revisions | Switches | Candidate p50 | Decision |
|---|---|---:|---:|---|
| [Spread bursts](https://github.com/zamorofthat/elida/blob/staging/benchmarks/kv-cache/experiments/08-matched-3bc5300.json) | `142ec39` → `1701537` | 0 → 102 | −1.89% | Held. AIPerf missed 11 fixed sends, leaving two valid rounds out of four. |
| [Reserve peer capacity](https://github.com/zamorofthat/elida/blob/staging/benchmarks/kv-cache/experiments/10-spill-gpu-abbd902.json) | `1701537` → `abbd902` | 79 → 32 | +14.27% | Held. All rounds were valid, but the latency target was missed. |

The first attempt motivated a narrower spill rule. On the second run, the rule reduced switches and uncached tokens, but did not meet the 20% latency target. The shared revision gave different switch counts in separate runs. Comparing 102 directly with 32 would overstate the effect. Both decisions describe the historical qualification evidence and leave the routing configuration unchanged.

## Phase 3 — Compare revisions

Run the same held-out tasks on both revisions with matched budgets and a fixed evaluator. Report paired task outcomes, unknown coverage, cost per successful task and tail latency. Keep incomplete pairs visible, separate different evaluator versions, and require enough independent runs for a useful comparison. A skipped isolation check or weaker enforcement disqualifies a candidate even when it is faster.

The [local runner](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/README.md) uses a fixed task list, fresh executions and alternating order. The [comparison API](../api.md#paired-comparisons) checks both sides against one plan and one reporter. Three complete pairs per task are the minimum for review. A single loss remains a regression even when the overall pass rate is unchanged. Inspect the individual task results and performance changes before recording a decision.

The end-to-end fixture runs six synthetic attempts through the proxy and deliberately fails one candidate attempt. It tests evidence handling and the CI exit code. Real model conclusions require a trusted evaluator, private held-out workload and actual paired runs.

A [local Qwen evaluation](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/local-evaluation.md) tested an agent using the two archived GPU experiments as evidence. On six new questions, adding per-build summaries to the lookup tool improved correct answers from two to four. Both variants missed two questions. A [separate Go repair study](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/local-evaluation.md#go-edit-selection-with-verifier-feedback) found no change in patch selection with either verifier diagnostics or a prior action. In [free-form repairs with structured observations](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/local-evaluation.md#structured-failure-evidence-on-new-go-tasks), both additional passes came from the same task and later failed a regression check. The decision remains on hold.

## Phase 4 — Review recommendations

Allow customer-selected optimizers to propose changes offline using only evidence within their scope. Treat evaluator input as untrusted data. A proposal must cite its evidence and include a rollback revision. Require explicit human approval, a limited rollout and regression checks. Outcomes alone never change routing, policy, model weights or prompts.

The [offline tool](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/README.md#offline-recommendations) passes a filtered history to the chosen optimizer. ELIDA accepts only revision labels, an objective and a timestamped evidence reference. The [review API](../api.md#recommendation-review-experimental-opt-in) separates the reporter from a named reviewer. A pending proposal needs an accepted matched comparison with a measured gain before the reviewer can approve a canary of at most 5%.

A second comparison uses new executions started after approval. The operator reports actual exposure and handles deployment and rollback. ELIDA records the check and flags regressions or excessive exposure for rollback. It never deploys changes. The end-to-end test simulates approval and detects a regression using synthetic traffic on loopback. Actual exposure and reviewer identity remain operator attestations.

## Phase 1 acceptance

Exercise a real proxy request through a named key and a local upstream. Verify a failed task can follow HTTP 200, duplicate reports are safe, conflicting reports fail, separate clients and evaluators cannot read or overwrite one another, and no request content appears. Test missing credentials, unavailable storage, malformed payloads, concurrent submissions, restart, retention and session ID reuse.
