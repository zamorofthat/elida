# Qualify a managed MCP catalog read

**Experimental and disabled by default.** This pilot authorizes one read of `dependency-01` from a registered local catalog. The [MCP policy preset](mcp-security.md) inspects proxied traffic independently. Neither feature discovers arbitrary local MCP installations.

## Prepare one isolated site

1. Choose a single Linux or macOS host, memory sessions and file-backed SQLite history. Follow the [agent controls configuration](agent-controls.md#configure-one-instance) and the [catalog registration steps](agent-controls.md#bind-catalog-reads-to-a-registered-mcp-server). Use synthetic data first.
2. Give a trusted operator exclusive access to the private runner socket, runner credential, named proxy key and host pipes. Run the worker under a different security principal. Deny direct access to the server, catalog, credentials, peer descriptors, logs and alternate network paths. Verify these boundaries independently on the actual site.
3. Pin the reviewed executable and resource. A new server, schema or resource requires an updated registration and a fresh turn. First confirm discovery without invoking the tool. Observe mode grants no authority.
4. Register a dedicated reader and start the [one-turn host](agent-controls.md#run-the-one-turn-host). Require a separate approver for the pilot. Confirm approval alone leaves the handler counter unchanged. An approved retry must produce one entry and one matching receipt. Treat every tool result as untrusted data.
5. Keep ordinary HTTP clients and drafts on their existing adapters. The one-turn host stops on an inference approval challenge. Its private retry signal applies only to tool review.

The test worker is a fixed probe. The Linux test launcher marks inherited descriptors above stderr close-on-exec with `close_range` (Linux 5.11 or later). The worker checks its remaining descriptors and uses seccomp to restrict file opens and connections. macOS applies a sandbox profile before launch. A passing probe establishes the tested boundaries for that fixture only. A production site must also verify service accounts, filesystem permissions, egress controls and inherited handles. Require interoperability with an independently implemented peer before claiming support beyond the fixture.

## Run the acceptance checks

The acceptance test reads `test/integration/testdata/agent-controls/mcp-cases.json` separately from the existing agent-control cases. From a HAR worktree, run the commands below with Go 1.27.5. Store evidence outside version control.

```sh
mkdir -p .har/artifacts/mcp
go test -race -count=10 -timeout=40m -v ./test/integration -run '^Test(MCP|AgentControls)' >.har/artifacts/mcp/race.log 2>&1
go test -race -count=1 -coverpkg=./internal/... -coverprofile=.har/artifacts/mcp/coverage.out -v ./test/integration -run '^Test(MCP|AgentControls)' >.har/artifacts/mcp/coverage.log 2>&1
go test -race -count=1 ./internal/proxy ./test/unit -run '^Test(OrdinaryToolCalls|MCPPreset)'
make bench-mcp-read
```

Repeat on macOS and Linux. For the optional offline Linux run, cache the Go 1.27 Docker image and modules first, then run `har env run-stage 3 mcp-linux` from the launching checkout. Substitute the active slot number. This stage runs the race and coverage commands in an isolated container and writes its log under `.har/artifacts/mcp-linux/` in the launching checkout. Confirm each case finishes once per repetition, with no skipped cases, unexpected grants or duplicate handler entries. Check logs for the synthetic private markers. Repeat the [Dex and OPA test](enterprise-controls.md#validate-with-dex-and-open-policy-agent) and verify two distinct identities in your site's approval flow.

Set a p95 budget before running the benchmark. The Make target builds one peer for 100 paired reads. The benchmark alternates which path goes first. Compare the p95 of the difference between the reviewed dispatch and the direct read with the budget.

Go reports the mean time for an approved retry through receipt delivery in `ns/op`. The `receipt-headers` metric ends when the runner receives the response headers. The initial challenge and simulated review have separate timings. Report cold startup and its sample count separately because a one-turn host starts on every launch. Model time, human wait and external policy latency require separate measurements.

## Reconstruct an operation

Preserve the operator's job, node and operation references, reviewer decision and independent peer observations. While the job is live, compare the [run tree](agent-controls.md#inspect-a-run) and the private runner lookup. On an authorized read-only copy of the history database, bind the opaque job reference to `?1`.

```sql
SELECT sequence, node_id, parent_id, operation_id, kind, revision,
       mcp_server, mcp_revision, delivery_withheld
FROM agent_events
WHERE job_id = ?1
ORDER BY sequence
```

Join by job, node and operation. A `read_authorized` row records permission. Only `read_succeeded` or `read_failed` records a confirmed outcome. A known success can have delivery withheld. When the host reports `authorization_unknown` or `not_sent`, check for a recorded grant even when the handler saw zero calls. Missing or invalid tool replies remain unresolved. A grant alone cannot establish whether the tool executed. The synthetic peer counter is independent of ELIDA. Keep its evidence private.

Use any available job and node references in session detail records to find related inference activity. The operation history lives in `agent_events`. The operator still joins these sources manually. Keep raw arguments, server replies, private handles and secrets out of reports.

## Stop and roll back

Stop on any unexpected call, duplicate, privacy leak, revocation failure, unexplained result or missed site budget. Suspend new dispatches, revoke the job and stop the managed child. Preserve the history, reviewer decisions and independent observations. Reconcile outstanding operations without replaying a read. A kill cannot undo an operation already sent.

Remove the dedicated registration and its launcher, then restart ELIDA without restoring old grants. Keep direct access closed. Recheck ordinary tool calls and the policy preset before resuming unrelated traffic.
