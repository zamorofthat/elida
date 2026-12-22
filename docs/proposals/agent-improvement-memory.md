# Agent improvement memory

**Status** — Post-1.0 proposal. Phase 1 is an opt-in local outcome API. This work does not change the release candidate.

## Purpose

When a team changes a model, tool or agent configuration, it needs to decide which earlier changes still help. A successful HTTP response tells us the request completed. A separate evaluator can tell us whether the patch passed its tests. Keep these signals distinct.

The [Self-Improvement Memory paper](https://arxiv.org/abs/2611.18856) motivates recording attempts, including failures, and their evaluation context. It does not establish that a change transfers to a particular deployment. Test each recommendation on the target workload.

## Phase 1 — Outcomes

See the [configuration and reporting example](../api.md#task-outcomes-experimental-opt-in).

A trusted runner gives each execution a fresh ID in the configured session header. The proxy adds the authenticated client namespace. Run one task attempt per session. The evaluator reads a small summary after history is saved, then reports the outcome with the exact start time it read. The runner should pass that start time along to any delayed jobs. Never reuse IDs for retries or refresh a stale timestamp to force a write.

- A task ID groups comparable attempts. An execution ID identifies one attempt. One evaluator can report once per session instance. The server derives the client and evaluator from a dedicated credential. Deployments map each named client to a single trust boundary and never reassign that identity while history exists.
- The trusted runner supplies agent, model, configuration and evaluator revisions. These are claims about the evaluated configuration. For a model change, record the actual model revision when known and discard ambiguous failover runs from model-specific comparisons.
- Keep the measured request count, token counts and session duration in SQLite. Store the evaluator's verdict, optional normalized score, failure category, cost and retry count separately. Unknown cost or score stays absent. A missing verdict is pending. An inconclusive evaluation is a recorded verdict.
- Scope reads and writes to one named client and one evaluator. Do not send the control administrator key to a CI worker. Use opaque identifiers. Exclude prompts, completions, tool arguments, arbitrary notes and secrets. Enable the API only on a protected control listener. All evaluation happens outside the inference path.
- Preserve the first result across retries, restarts and saves of the same session. A different start time invalidates the earlier attachment. Expire outcomes with their parent history. Database administrators remain trusted. A later evaluation is separate from the original SDR integrity proof.

## Phase 2 — Remember attempts

Group results by recurring problem within the same client. Give every proposed change an immutable ID linked to a baseline, candidate revision, hypothesis, predicted effect, selection criteria, workload digest, observed results and reviewer decision. Preserve rejected changes. Keep raw traces in the customer's evidence store. Only approved, sanitized references belong in the experiment record.

Start with the [matched KV experiment](kv-routing-validation-plan.md). Reconstruct the choice to reserve capacity before spilling a session. Record all workload profiles, switch counts, uncached tokens, latency and failed timing controls. Import historical evidence as a separate experiment source. Never fabricate sessions or scores to fit the phase 1 endpoint.

## Phase 3 — Compare revisions

Run the same held-out tasks on both revisions with matched budgets and a fixed evaluator. Report paired task outcomes, unknown coverage, cost per successful task and tail latency. Keep incomplete pairs visible, separate different evaluator versions, and require enough independent runs for a useful comparison. A skipped isolation check or weaker enforcement disqualifies a candidate even when it is faster.

## Phase 4 — Review recommendations

Allow customer-selected optimizers to propose changes offline using only evidence within their scope. Treat evaluator input as untrusted data. A proposal must cite its evidence and include a rollback revision. Require explicit human approval, a limited rollout and regression checks. Outcomes alone never change routing, policy, model weights or prompts.

## Phase 1 acceptance

Exercise a real proxy request through a named key and a local upstream. Verify a failed task can follow HTTP 200, duplicate reports are safe, conflicting reports fail, separate clients and evaluators cannot read or overwrite one another, and no request content appears. Test missing credentials, unavailable storage, malformed payloads, concurrent submissions, restart, retention and session ID reuse.
