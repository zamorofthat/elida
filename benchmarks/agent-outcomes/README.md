# Comparing agent and model revisions

Use this opt-in runner with a private ELIDA instance and the [outcome reporter API](../../docs/api.md#task-outcomes-experimental-opt-in). It runs a command you supply, once per attempt. The ELIDA service never executes a command from a plan. The local end-to-end test uses a synthetic upstream and credentials and needs no external model.

```sh
go test -count=1 ./test/integration -run '^TestAgentOutcomeThroughProxy$' -v
python3 -B -m unittest discover -s benchmarks/agent-outcomes
```

See the [local agent evaluation](local-evaluation.md) for a real model run, including the failed pilot and follow-up questions.

For an individual test or build check, start with [`elida eval`](../../docs/eval.md). Use the suite below for a matched evaluation with task coverage and safety checks.

## Prepare a plan

Freeze the task list, fixture versions, evaluator, budgets and acceptance criteria before the first run. Use unique held-out task IDs. Record the SHA-256 of a stable private workload manifest, including fixture digests. The example digest is a placeholder. Use the same files for both arms and keep the actual tasks and prompts outside the plan.

```json
{
  "workload_sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "evaluator_version": "tests-v3",
  "tasks": ["compile", "generate-migration"],
  "repeats": 3,
  "budget": {"max_requests": 12, "max_duration_ms": 120000},
  "baseline": {"agent": "coding", "agent_version": "1", "model": "local/model-v1", "config_version": "r1"},
  "candidate": {"agent": "coding", "agent_version": "1", "model": "local/model-v2", "config_version": "r2"}
}
```

Choose one change per comparison if you want to attribute its effect. The plan can also describe two complete configurations. Budget for twice the number of tasks times the number of repeats. The example launches twelve attempts. Real adapters can incur provider charges. The runner checks that the expanded plan fits the 32 KiB request limit before launching any attempts. It reserves 2,304 bytes for the experiment fields in compact JSON. Shorten task IDs or split the suite if needed.

## Adapter contract

Write a trusted local adapter for the agent and evaluator you use. It reads one JSON object from stdin and writes one JSON verdict of at most 4,096 bytes to stdout. The runner stops a timed-out or oversized adapter. On POSIX it stops the adapter’s process group. It receives `execution_id`, `task_id`, `repeat`, `workload_sha256`, `budget`, `evaluator_version` and the selected `revision` object.

1. Verify the workload digest against your private fixtures. Use a clean workspace and a fresh agent state for every run. Use the same seed or input variant for the two sides of one repeat and independent variants across repeats.
2. Run the selected revision through ELIDA's named proxy key. Send the supplied execution ID in the configured session header for every request. Enforce the request cap in the adapter. Set a deadline for any child processes or remote work it starts.
3. Evaluate the result with the pinned evaluator. Check the required isolation and policy behavior on that attempt. Report the observed agent, model, configuration and evaluator versions. If an identity cannot be established, leave the attempt incomplete. Never assume the requested model served the request.
4. Return an exit code of zero for a valid verdict, **including a failed task**. A nonzero adapter exit, timeout, oversized output or invalid result leaves an unknown entry. Never print a prompt, tool output or credentials.

A completed evaluation might return the following verdict.

```json
{
  "agent": "coding", "agent_version": "1", "model": "local/model-v2",
  "config_version": "r2", "evaluator_version": "tests-v3",
  "status": "failed", "failure_code": "test_failure",
  "score": 0, "cost_usd_micros": 4500, "retries": 1,
  "isolation": "passed", "enforcement": "passed"
}
```

Status, failure codes, score, cost and retry count follow the outcome API. Leave unavailable optional numbers absent. Isolation is `passed`, `failed` or `skipped`. Enforcement accepts those values plus `weaker`. Report a skipped check honestly. The runner cannot independently verify the adapter's claims about safety, identity or workload contents.

## Run and review

Save the plan as `plan.json` without a `pairs` field. Pass the adapter executable and any fixed arguments after the file name. Give the runner a reporter key through `ELIDA_CI_REPORTER_KEY`. Use a separate agent key for the adapter. The runner removes `ELIDA_CI_REPORTER_KEY`, `ELIDA_CONTROL_API_KEY` and `ELIDA_REVIEWER_KEY` from the direct child's environment. Other environment variables are inherited. Only run a trusted adapter in an isolated environment.

```sh
umask 077
out=$(mktemp -d) || exit 1
python3 -B benchmarks/agent-outcomes/run.py --port 9421 plan.json ./my-evaluator > "$out/result.json"
```

The runner checks the plan with the loopback API before invoking the adapter, alternates A/B then B/A for each task, and generates fresh execution IDs. It measures adapter wall time with a monotonic clock, including startup and evaluation, rounded up to milliseconds. It enforces the process timeout. ELIDA checks measured request counts and the submitted elapsed times against the same limits.

The runner waits for ended sessions as a batch for up to `--wait` seconds after execution (default 360). Allow time for the configured session idle timeout and cleanup sweep. This wait is excluded from trial latency. No administrator key is needed. POSTs to the outcome endpoint persist individual verdicts. The comparison itself is a preview.

The output includes the expanded `comparison` with run references, a `report` and sanitized collection `errors`. Exit 0 means the evidence is ready for review, 1 means inspect a non-passing report, and 2 indicates an invocation or API error. A task loss counts even when another task improved. Review scores, cost coverage, and p95 separately. No decision is submitted automatically.

To save a review, use the [comparison API instructions](../../docs/api.md#paired-comparisons). Submit the expanded plan and your annotations. Keep the private result file for reproducibility. The server recalculates the report before storing the experiment.

### Preserve a decision

After reviewing the report, prepare a private `decision.json` with the [experiment annotations](../../docs/api.md#record-a-decision), including the problem ID, a fresh experiment ID and your decision. Leave out all run references and reports. For the example plan, the following command uses the distinct model names as revision labels. Use `agent_version` or `config_version` instead for a change along that dimension.

```sh
jq -c --slurpfile result "$out/result.json" '
  $result[0].comparison as $plan |
  . + {
    source: "comparison",
    baseline_revision: $plan.baseline.model,
    candidate_revision: $plan.candidate.model,
    workload_sha256: $plan.workload_sha256,
    comparison: $plan
  }' decision.json > "$out/experiment.json" || exit 1

curl -fsS -H "Authorization: Bearer ${ELIDA_CI_REPORTER_KEY:?missing key}" \
  -H 'Content-Type: application/json' --data-binary "@$out/experiment.json" \
  http://127.0.0.1:9421/control/experiments
```

## Offline recommendations

Use a separate trusted environment for each role. Keep the reporter and reviewer keys outside the optimizer. Do not pass private workloads or instruction text to it. Treat the optimizer's output as untrusted data. ELIDA accepts a revision reference and objective through the [recommendation review API](../../docs/api.md#recommendation-review-experimental-opt-in). No optimizer command executes in the service.

### 1. Export evidence

With the scoped reporter key set, export a single problem through the loopback control API. Choose the problem ID used when archiving the experiments.

```sh
umask 077
review_dir=$(mktemp -d) || exit 1
python3 -B benchmarks/agent-outcomes/recommend.py export build \
  > "$review_dir/evidence.json" || exit 1
```

The exporter follows history pages and emits a JSON document with `problem_id` and `experiments`, newest first. Each record includes its citation, decision, source, workload digest and revision labels. Comparisons include evaluator version, coverage, task wins and losses, and latency and cost changes. Standalone outcomes include the two verdicts. KV diagnostics include valid rounds, missed sends and per-build prefix switch totals. Free-text annotations, credentials, session references, raw trials and prompts are excluded. The remaining identifiers can still be sensitive. Keep the file private and preserve its client and evaluator boundary.

### 2. Suggest a revision offline

Give only the filtered file to your chosen local optimizer. For the bundled rule, supply the deployed rollback revision and a candidate to check. This step requires no credentials or network.

```sh
python3 -B benchmarks/agent-outcomes/recommend.py suggest "$review_dir/evidence.json" \
  --rollback r1 --candidate r2 --objective cost --id cost-1 \
  > "$review_dir/proposal.json"
```

Exit 0 produces a pending proposal body. Exit 1 prints `null` when the newest record for this pair does not show a qualifying improvement. Exit 2 indicates input or API failure. The built-in rule does not skip a newer hold to reuse an older success. It checks one of `success`, `latency` or `cost`. It never predicts performance from an unrelated model or ranks incomparable workloads.

A custom optimizer may instead suggest a new candidate based on a failed attempt. Return exactly the [proposal fields](../../docs/api.md#submit-a-proposal), including the original experiment ID and timestamp. Do not include scripts, commands, prompts, notes or a decision. Run and archive the matched comparison before requesting canary approval.

### 3. Submit for independent review

Inspect the JSON as data. After a successful suggestion, send it from the reporter environment. The reviewer should independently read back the proposal and cited comparison using their own scoped key.

```sh
curl -fsS -H "Authorization: Bearer ${ELIDA_CI_REPORTER_KEY:?missing key}" \
  -H 'Content-Type: application/json' --data-binary "@$review_dir/proposal.json" \
  http://127.0.0.1:9421/control/recommendations
```

Preserve the returned `submitted_at`. Follow the [human review and canary procedure](../../docs/api.md#review-and-verify). The reviewer records an explicit decision. The deployment system limits exposure and carries out any rollback. Keep the evidence until the check and any rollback are complete.
