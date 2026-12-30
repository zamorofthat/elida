# Control API

The control API defaults to `127.0.0.1:9090`. Home installations use
`127.0.0.1:9421`. See the [proposed 1.x operation list](stability.md#control-api-operations)
before building a client. Experimental fields can appear inside stable responses.

[Experimental enterprise controls](enterprise-controls.md) add OIDC roles, approval requests and fleet management. The guide includes the required credentials and request examples for `/control/approvals`, `/control/fleet` and `/control/fleet/sync`.

[Agent run registration](agent-controls.md) adds an opt-in operator route and a private Unix socket for local runners.

## Dashboard

Open `http://localhost:9090/` in your browser for the web dashboard.

## Endpoints

### Health & Stats

```bash
# Liveness (unauthenticated): {"status": "ok", "timestamp": ...} and nothing
# else. It reports no detector state — not the capability, the effective mode,
# the threshold-set match or the breaker. Those five facts together answer
# "is anything enforcing, and is it working right now", which is free
# reconnaissance for anyone who can reach this port, so they live on the
# authenticated /control/decision. They were on this route in v0.30.0 and
# v0.31.0.
curl http://localhost:9090/control/health

# Compatibility escape hatch, deprecated: if something already scrapes the
# five removed fields, ELIDA_CONTROL_HEALTH_LEGACY_DECISION=true restores the
# decision block on this route in exactly the shape v0.30.0 and v0.31.0
# served. It logs a warning at startup and will be removed; move readers to
# /control/decision. It does not affect /control/ready.

# Readiness returns a status code with no body. It returns 503 if enabled
# semantic detection or session history storage is degraded.
# Route new traffic away on 503. Keep /control/health as the liveness probe.
curl -i http://localhost:9090/control/ready

# Aggregate stats. Alongside the session counters the response carries
# capabilities, which reports optional subsystems that are switched off in
# this process so a client can tell "disabled" from "enabled with no data":
#   "capabilities": {"voice": {"enabled": false, "protocols": []}}
# Voice is true only when the WebSocket transport AND
# websocket.voice_sessions.enabled are both on; protocols lists what will
# actually be parsed. The dashboard uses it to decide whether to offer the
# Voice tab at all.
curl http://localhost:9090/control/stats
```

A request to `/control/stats?runtime=1` also returns `heap_live_bytes` from the last completed
garbage collection and the current `goroutines` count. Reading these counters
does not force garbage collection.

With SQLite history enabled, `GET /control/stats` includes a `history` object.
`degraded` indicates a pending retry, a queue fault or blocked admission.
`pending` and `pending_bytes` report queued endings and their serialized
size. `failed_writes` counts unsuccessful history writes, including retries.
`queue_failures` counts failures while accessing the durable queue.
`recovered` counts endings cleared by replay and `dropped` counts endings
that could not be retained. Counters reset on restart. The durable queue
restores its pending counts from disk.

When `durable` is true, `capacity_bytes` gives the configured database
limit, `used_bytes` counts occupied SQLite pages including overhead and
`reserve_bytes` gives the admission margin. Filesystem use can be higher
because SQLite retains reusable pages and uses a journal.

With strict recovery, `admission_blocked: true` means new HTTP sessions
and WebSocket upgrades that need a new session receive HTTP 503,
`Retry-After: 1` and `{"error":"history_unavailable"}`. Existing sessions,
kill and terminate remain available. Readiness can return 503 while
a backlog drains even if admission is still open.
See [recovering session history](deployment.md#recovering-session-history).

### Sessions

```bash
# List active sessions
curl http://localhost:9090/control/sessions?active=true

# Get session details
curl http://localhost:9090/control/sessions/{session-id}

# Turns (live sessions): violation turns carry event_id, event_category,
# source_role, evidence_only and, for a correlation match,
# correlation: {match_id, event_count}
curl http://localhost:9090/control/sessions/{session-id}/turns

# Semantic detection status (authenticated): includes shadow_matches_dropped
# and, when a shadow correlator runs, shadow_correlation (its counters)
curl http://localhost:9090/control/decision

# View session history (persisted)
curl http://localhost:9090/control/history

# Get one persisted session
curl http://localhost:9090/control/history/{session-id}
```

### Session Lifecycle

```bash
# Kill a session and block subsequent requests for that session ID
curl -X POST http://localhost:9090/control/sessions/{session-id}/kill

# Terminate a session so it cannot be resumed
curl -X POST http://localhost:9090/control/sessions/{session-id}/terminate

# Resume a killed session that has not been terminated
curl -X POST http://localhost:9090/control/sessions/{session-id}/resume

# Send a session that failed over back through normal routing
curl -X POST http://localhost:9090/control/sessions/{session-id}/unpin
```

### Policy & Flagging

```bash
# View flagged sessions (policy violations)
curl http://localhost:9090/control/flagged

# Get one flagged session
curl http://localhost:9090/control/flagged/{session-id}
```

#### Semantic decision records

Three detail responses explain each semantic violation and enforcement action:

| Endpoint | Fields |
|----------|--------|
| `GET /control/sessions/{id}` | `semantic_decisions` |
| `GET /control/flagged/{id}` | `semantic_decisions`, `semantic_decisions_dropped` |
| `GET /control/history/{id}` | `semantic_decisions`, `semantic_decisions_dropped` |

`semantic_decisions` holds one record per semantic decision recorded as a violation (bounded at 256 per session, evidence-only records evicted first); never request content. Records are oldest first. Each one has `event_id`, `rule_name`, `event_category`, `severity`, `effective_severity`, `source_role`, `message_index`, `evidence_only`, `would_contribute_points`, `timestamp` and `evidence`. `evidence` is the decision metadata: `signal`, `probability`, `aux_probability`, `vetoed`, `model`, `model_version`, `model_checksum`, `threshold_set`, `decision_id`, `transform`, `transform_depth`, `window_start_byte`, `window_end_byte`, `coverage_complete`, `execution_mode` and `protection_scope`. `semantic_decisions_dropped` counts the records the bound evicted or dropped. The list endpoints (`GET /control/sessions`, `GET /control/flagged`, `GET /control/history`) leave `semantic_decisions` out to keep their payloads small. `GET /control/flagged` still reports `semantic_decisions_dropped` when it is above 0; the other two list endpoints leave it out as well.

A violation object (`violations[]` in the flagged and history responses) carries `semantic` for a semantic rule: the same metadata as `evidence`, from the rule's representative decision (the most consequential so far). Its `event_id` names that decision. That decision's record may have been evicted by the bound, so a lookup by `event_id` can miss.

When a session ID is reused, history (`GET /control/history/{id}`) keeps the earlier sessions' records ahead of the current session's, with duplicate `event_id`s removed. Carried records are capped so the total stays at 256 or fewer, keeping the newest. The current session's own records are always kept. `semantic_decisions_dropped` also counts the carried records the cap removed.

#### Correlation evidence

A `correlation.<rule>` violation (in `violations[]` of the flagged, history and history-list responses) carries `correlation` (object): `match_id` (string), `rule` (string), `shape` (string, `repeated` or `sequence`), `mode` (string, `audit` or `enforce`), `event_ids` (string array: the contributing events in time order; semantic decisions' `event_id`s, tool event IDs `te_…`, or other violations' `event_id`s), `categories` (string array), `first_event` and `last_event` (RFC3339 timestamps). It is absent on every other violation and on rows written before it existed. The violation's own `event_id` is the match ID (`cm_…`). Only the retained match per rule is shown and persisted in full (one display entry per rule); a later firing of the rule replaces the earlier evidence. Earlier firings leave at most an in-memory event identity (`violation_events` on the live `GET /control/flagged/{id}`, not persisted) and the rule's violation count, never their correlation evidence; `violation_detected` rows are written at session end from the retained list. Neither surface promises a complete match ledger.

Shadow-mode matches are `correlation_shadow` (array) on `GET /control/sessions/{id}` (live) and `GET /control/history/{id}` (persisted), omitted when empty. Each entry has `timestamp`, `match_id`, `rule`, `shape`, `severity`, `mode`, `event_ids` (shadow decision IDs), `categories`, `first_event` and `last_event`. Entries are newest first, at most 50; on reuse of a session ID the earlier sessions' entries are carried behind the current session's, deduplicated by `match_id`, 50 in total, and carrying does not recover entries already dropped. The list endpoints omit it. `semantic_shadow` is exported to OTEL logs only under `telemetry.semantic_shadow_logs: true`; this endpoint is unaffected.

A session keeps its newest 50 `semantic_shadow` decisions and its newest 50 `correlation_shadow` matches. `GET /control/sessions/{id}` reports `semantic_shadow_dropped` and `correlation_shadow_dropped` (integers, omitted when 0): how many entries each list discarded at that cap. They are the only trace of what was lost. They describe live sessions; the persisted record under `/control/history` does not carry them yet.

`GET /control/decision` reports `shadow_matches_dropped` (integer: shadow matches discarded because their session ended or its ID was reused while the match was computed) and `shadow_correlation` (object, present only when a shadow correlator runs): the shadow correlator's engine counters, the same engine fields policy correlation reports under `correlation` on `GET /control/flagged/stats` (`rules`, `shards`, `sessions`, `history_events`, `events_observed`, `events_ignored`, `duplicate_events`, `events_dropped`, `history_evicted`, `sessions_evicted`, `matches`, `cooldown_suppressed`, `duplicate_matches`).

`GET /control/sessions` and `GET /control/sessions/{id}` report `system_prompt_changes` (integer, omitted when 0): how many times the session's primary system prompt changed to one the session had not scanned before. A change is often legitimate (a deployment, a new agent) and sometimes the only trace of a caller rewriting the rules mid-session, so it is worth alerting on a session that shows several. Returning to a prompt already scanned, which a subagent sharing its parent's session ID does on every request, and other system messages are not counted. The count is kept with the session, including in Redis, and is not part of the persisted history record.

`GET /control/sessions/{id}/turns` violation turns carry `event_id` (string), `event_category` (string), `source_role` (string), `evidence_only` (bool) and, for a correlation match only, `correlation` (object: `match_id` string, `event_count` integer, the full count of contributing events), each omitted when empty. The full evidence is on the flagged and history responses. Message turns carry the message content and tool-call turns carry the tool arguments and result; the endpoint is authenticated but is not content-free (it is the conversation-stream API). When redaction is on, message content, tool arguments and tool results are redacted as they are served.

`violation_detected` events (`GET /control/events`) carry `event_id`, `event_category` and `source_role` (strings, omitted when empty) beside the existing fields.

### Behavioral Panel

```bash
# Seated behavioral-panel members and their rolling stats (authenticated)
curl http://localhost:9090/control/panel
```

`GET /control/panel` returns `{"members": [...]}`, one entry per seated member in seat order (an empty list when no panel runs). Each member has `name`, `version`, `shadow` (bool), `weight` (0..1) and four rolling stats: `sessions_scored` (integer), `mean_anomaly`, `p95_anomaly` (0..1) and `veto_count` (integer). The stats are content-free, kept in memory since boot, and zeros are returned rather than omitted. `sessions_scored` and `veto_count` count every assessment since boot, so a session scored during M3-lite warm-up counts, with anomaly 0. `mean_anomaly` and `p95_anomaly` cover the last 1000 scores per seat; the p95 is the nearest-rank 95th percentile.

```json
{"members": [
  {"name": "m3-lite", "version": "1", "shadow": false, "weight": 1,
   "sessions_scored": 412, "mean_anomaly": 0.03, "p95_anomaly": 0.25, "veto_count": 0},
  {"name": "tool-chain", "version": "<artifact generated_by>", "shadow": true, "weight": 1,
   "sessions_scored": 412, "mean_anomaly": 0.21, "p95_anomaly": 0.88, "veto_count": 0}
]}
```

`GET /control/history/{id}` also returns `panel_opinions` (array), omitted when empty: one content-free entry per member seated when the session ended, in seat order. Each entry has `member`, `shadow`, `weight`, `anomaly` and, when set, `veto`, `bucket`, `distance`, `perplexity`, `percentile`, `class_used` and `reason` (see [Session Records](session-records.md#panel-opinions) for the fields). The list endpoint (`GET /control/history`) leaves `panel_opinions` out to keep its payload small. On reuse of a session ID the latest session's opinions replace the earlier ones. See [Behavioral Panel](panel.md) for how to read them.

### Voice Sessions (WebSocket)

```bash
# Live voice sessions
curl http://localhost:9090/control/voice

# Persisted voice CDRs with transcripts
curl http://localhost:9090/control/voice-history

# TTS request tracking
curl http://localhost:9090/control/tts
```

### Event Audit Log

```bash
# All events
curl http://localhost:9090/control/events

# Filter by session
curl http://localhost:9090/control/events?session_id=abc123

# Filter by type and severity
curl http://localhost:9090/control/events?type=violation_detected&severity=critical

# Events for specific session
curl http://localhost:9090/control/events/{session-id}

# Event statistics
curl http://localhost:9090/control/events/stats
```

**Event types:** `session_started`, `session_ended`, `violation_detected`, `policy_action`, `tool_called`, `tokens_used`, `risk_escalated`, `kill_requested`

## Kill Block Modes

A kill blocks the targeted session ID. The same client can have other active sessions. An eligible resume lifts the block early.

| Mode | Behavior | Use Case |
|------|----------|----------|
| `duration` | Blocks for a specific time (e.g., 30m) | Standard rate limiting / cooldown |
| `until_hour_change` | Blocks until the clock hour changes | Aligns with session ID regeneration |
| `permanent` | Blocks until process restart in memory. No key expiry in Redis. | Compromised sessions |

Requests to a blocked session return `403 Forbidden`.

### Choosing the block for one kill

The kill request takes an optional JSON body that replaces the configured
`kill_block` for that session only:

```bash
# Block requests for this session for 30 minutes
curl -X POST http://localhost:9090/control/sessions/client-abc123/kill \
  -H 'Content-Type: application/json' -d '{"block": "30m"}'
# {"status":"killed","session_id":"client-abc123","block":"30m"}

# Apply a permanent block for this session
curl -X POST http://localhost:9090/control/sessions/client-abc123/kill \
  -d '{"block": "permanent"}'
```

`block` is `permanent`, `until_hour_change`, or a positive duration such as
`90s`, `30m` or `2h`. Leave the body out, or send `{}` or `"default"`, to use
the configured block. Anything else is a `400` and the session is not killed.
Resuming a session forgets its block. A killed session's `kill_block` and
`blocked_until` (absent for `permanent`) are in the session JSON.

The dashboard's Kill button opens this choice next to the button, with
Default, 5 minutes, 30 minutes, 1 hour, 24 hours, a custom number of minutes
and Permanent.

With the memory store, ELIDA retains a killed session for at least the block
interval unless resumed. Cleanup also observes the normal retention period.
An explicit ID is refused while its killed record remains. Generated client
sessions can be replaced after the block expires. Permanent blocks consume
one entry per kill and disappear on process restart with the memory store.
Redis keeps a timed block through its deadline. A permanent kill can
survive an ELIDA restart, and resuming restores normal expiry. See
[Redis session state](configuration.md#redis-session-state).

### Kill acknowledgements

HTTP 200 confirms that ELIDA applied the block. With Redis, ELIDA also
requires a confirmed write and a `PUBLISH` result of at least one subscriber.
That subscriber can be the issuing replica. HTTP 200 does not confirm that
every replica received the kill. The same rules apply to terminate and
`DELETE /control/sessions/{id}`.

A disconnected replica can keep serving an existing stream until it
resubscribes. After resubscribing, it checks the stored state of local
sessions and cancels requests whose original session is no longer active
or cannot be verified. A kill followed by a resume during the outage still
cancels the original requests. New requests use the resumed session.

A kill interrupts pending HTTP requests, including a stalled provider read.
If ELIDA already sent stream headers, the stream ends with its original
status. If publication failed and a peer stayed connected, an existing
stream can continue until that peer checks the session again. Subsequent
requests check the stored block.

| HTTP status | Response | Operator action |
|---|---|---|
| 503 | `session_store_unavailable` | ELIDA could not confirm the read or write. The outcome may be unknown. Check `GET /control/sessions/{id}` after recovery before retrying. |
| 503 | `kill_notification_failed` with `persisted: true` | ELIDA saved the block and signaled local requests. Check Redis Pub/Sub and verify active requests on other replicas. |
| 409 | `session_changed` | A concurrent lifecycle change or ID reuse invalidated the command. Read the current session before deciding whether to retry. |

Session detail, resume and unpin also return 503 for session store errors.
An actual missing ID still returns 404. HTTP and WebSocket admission return
503 before forwarding when ELIDA cannot verify session state. A confirmed
block still returns 403. Policy violations remain blocked even if ELIDA
cannot confirm termination.

Use the [history recovery procedure](deployment.md#recovering-session-history)
to check SQLite history health separately.

```bash
# Kill a runaway Claude Code session
curl -X POST http://localhost:9090/control/sessions/client-abc123/kill
# {"session_id":"client-abc123","status":"killed"}

# All subsequent requests from that IP → 403 until block expires
```

### Settings (Layered Configuration)

ELIDA supports dynamic settings management with a layered hierarchy. See [configuration.md](configuration.md#settings-hierarchy-layered-configuration) for details.

```bash
# Get merged settings (all layers combined)
curl http://localhost:9090/control/settings

# Save settings (applies instantly, no restart)
curl -X PUT http://localhost:9090/control/settings \
  -H "Content-Type: application/json" \
  -d '{"policy":{"mode":"audit"}}'

# Change semantic detection to enforce: needs explicit confirmation, and is
# refused with 400 while policy.mode is audit. Only decision.mode and
# decision.preprocessing.* change at runtime; a restart-only decision key set
# to anything but its value in force is refused with 400 naming it, and
# omitting one is never a change, so partial saves like these work even with
# a stale value in settings.yaml (see configuration.md, "Changing decision
# settings at runtime").
curl -X PUT 'http://localhost:9090/control/settings?confirm=enforce' \
  -H "Content-Type: application/json" \
  -d '{"decision":{"mode":"enforce"}}'

# Reset to defaults (removes UI overrides)
curl -X DELETE http://localhost:9090/control/settings
```

**Additional endpoints:**

```bash
# Get default settings (read-only, from elida.yaml + env vars)
curl http://localhost:9090/control/settings/defaults

# Get local overrides only (settings.yaml)
curl http://localhost:9090/control/settings/local

# Get diff — what's changed from defaults
curl http://localhost:9090/control/settings/diff
```

**Settings structure:**

```json
{
  "policy": {
    "enabled": true,
    "mode": "enforce",
    "preset": "standard",
    "risk_ladder": {
      "enabled": true,
      "warn_score": 5,
      "throttle_score": 15,
      "block_score": 30,
      "terminate_score": 50
    },
    "custom_rules": []
  },
  "capture": {
    "mode": "flagged_only",
    "max_capture_size": 10000,
    "max_per_session": 100
  },
  "failover": {
    "enabled": false,
    "max_retries": 2,
    "auto_select": true
  }
}
```

## Task outcomes (experimental, opt-in)

Use `/control/outcomes` to link a CI verdict or human assessment to one ended session. See the [agent improvement memory design](proposals/agent-improvement-memory.md) for the proposed comparison workflow. No outcome changes an enforcement or routing decision.

For a local command or CI check, [`elida eval`](eval.md) handles the read, verification and submission steps. The outcome view includes `has_failover: true` when the run has failover evidence or its failover record cannot be parsed. The CLI excludes those runs from model-specific results.

### Configure one evaluator

Merge this fragment into an existing configuration. Use three distinct secrets, keep the control listener private and grant the evaluator only `ELIDA_CI_REPORTER_KEY`. The proxy and evaluator each need their own credentials.

```yaml
proxy:
  auth:
    enabled: true
    keys:
      - name: build-team
        key: "${ELIDA_BUILD_AGENT_KEY}"
session:
  header: X-Session-ID
storage:
  enabled: true
control:
  enabled: true
  listen: "127.0.0.1:9421"
  auth:
    enabled: true
    api_key: "${ELIDA_CONTROL_API_KEY}"
  outcome_reporters:
    - client: build-team
      name: ci
      key: "${ELIDA_CI_REPORTER_KEY}"
```

The reporter name follows the client name rules. A client/name pair identifies an evaluator across key rotations. Each reporter can read the run counters for its client and only its own verdicts and experiment history. Give distinct clients separate names and never reassign a name while its history remains. Run the agent with its named proxy key via `X-Elida-API-Key`. Shared proxy credentials and requests that bypass authentication through trusted networks lack a named identity. ELIDA reserves the configured reporter client's session prefix. Shared and trusted HTTP requests and raw WebSocket upgrades that supply this prefix receive 403.

### Read the run and report the result

1. Assign a new execution ID per run, such as `build-1042-1`. Use it as the session header for every agent request in this run. Use a stable task ID across comparable runs.
2. After the session ends and history is saved, read the run with its original, unprefixed ID. Persist the returned `start_time` alongside the ID in the evaluation job. The example uses `jq`.
3. Submit the verdict with that timestamp. A delayed retry must use the original payload. If the execution ID was reused, investigate the mismatch before reporting.

```sh
url=http://127.0.0.1:9421/control/outcomes
auth="Authorization: Bearer ${ELIDA_CI_REPORTER_KEY:?missing outcome key}"
run=$(curl -fsS -H "$auth" "$url?execution_id=build-1042-1") || exit 1
started=$(printf '%s' "$run" | jq -er '.start_time') || exit 1
curl -fsS -H "$auth" -H 'Content-Type: application/json' -X POST "$url" -d @- <<JSON
{
  "execution_id": "build-1042-1",
  "start_time": "$started",
  "task_id": "compile-fixture",
  "agent": "coding-agent",
  "agent_version": "1.2",
  "model": "local/model-v2",
  "config_version": "git-2afbb31",
  "evaluator_version": "checks-v3",
  "status": "failed",
  "failure_code": "test_failure",
  "score": 0,
  "retries": 0
}
JSON
```

Send one JSON object of at most 4,096 bytes. Unknown fields are rejected. Use opaque labels without secrets, prompts or personal data. Existing session capture and redaction settings remain independent. For paired evaluation, include the optional [trial context](#collect-evidence) on first submission.

| Input | Contract |
|---|---|
| `execution_id` | Required, 1–64 characters from `A-Za-z0-9._:-` |
| `start_time` | Required, RFC 3339 with the full fractional precision returned by GET |
| `task_id`, `agent`, `agent_version`, `model`, `config_version`, `evaluator_version` | Required labels, 1–128 characters matching `[A-Za-z0-9][A-Za-z0-9._:/@+-]*` |
| `status` | `passed`, `failed` or `inconclusive` |
| `failure_code` | Required for failed runs only. Use `test_failure`, `timeout`, `policy_denied`, `tool_error`, `invalid_output` or `other` |
| `diagnostic` | Optional [verifier code](eval.md#verifier-diagnostics-and-corrections) on a failed `test_failure` only |
| `evidence` | Optional with a diagnostic. One [structured observation](eval.md#structured-failure-evidence) with four required strings, `condition`, `subject`, `expected` and `observed`. Measurements also use strings. |
| `correction` | Optional on a passing run. Includes a matching `action` and a `failure` object with the earlier `execution_id` and exact `start_time` |
| `score` | Optional number from 0 to 1 inclusive |
| `cost_usd_micros`, `retries` | Optional nonnegative integers. One million microdollars equals one US dollar |

For example, a failed verification may include `"diagnostic":"boundary_error","evidence":{"condition":"empty_input","subject":"entry_count","expected":"0","observed":"1"}`. A passing retry can include `"correction":{"failure":{"execution_id":"build-1042-1","start_time":"2026-01-01T00:00:00Z"},"action":"adjust_bounds"}`. The server validates the earlier failure in the same transaction. Diagnostics and corrections require at least one request and no failover. The two runs need distinct IDs, increasing start times and the same client, evaluator, task, tool, tool version, model and evaluator version. An unavailable or incompatible failure returns 409. These fields are claims by the trusted reporter. A stored correction preserves its reference after the failure expires. The CLI checks the referenced failure again before recall.

GET and POST return the session state, start time, duration in milliseconds, request and token counters, execution ID, client, evaluator and `outcome`. A pending verdict is `null`. After submission, `outcome` holds the evaluator-supplied fields and `recorded_at` gives the server timestamp. Missing measurements remain absent. An explicit zero stays zero.

The first POST returns 201. An identical retry returns 200 with the original timestamp. Equivalent RFC 3339 offsets identify the same instant for both the execution and a correction’s referenced failure. A different result or a stale start time returns 409. Malformed input returns 400, an oversized body 413 and the wrong media type 415. A missing or invalid reporter key returns 401. The route returns 403 when disabled, 404 for unavailable, active or out-of-scope sessions, and 503 when the history store is unavailable. Session expiry under the storage retention policy also deletes outcomes.

A resumed execution is ineligible for evaluation, including after it ends again. A delayed verdict still carries the original start time, so use a fresh execution ID for the next evaluated attempt. Resume returns 503 if ELIDA cannot invalidate a reporter client's saved ending. A failed live session lookup also prevents recording an outcome. Previously archived decisions retain their original evidence.

## Experiment history (experimental, opt-in)

Use the [outcome reporter configuration](#configure-one-evaluator) above. A reporter can read and submit experiments only for its configured client and evaluator. The control administrator key and proxy key cannot access these endpoints. Protect the listener and the history database. Treat submitted decisions as claims from the reporter. They never trigger deployments or routing changes.

### Record a decision

POST a single JSON object to `/control/experiments` with the reporter bearer key. Use a stable `problem_id` for a recurring issue and a fresh `experiment_id` for each attempted change. The following example assumes the reporter has already recorded two outcomes.

```json
{
  "experiment_id": "compile-1043",
  "problem_id": "missing-build-output",
  "source": "outcomes",
  "baseline_revision": "git-2afbb31",
  "candidate_revision": "git-71bfdf0",
  "workload_sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "change": "Compile before running tests.",
  "hypothesis": "Tests need the generated files.",
  "expected_effect": "The failing build passes.",
  "selection_criteria": "Pass the same fixture on two runners.",
  "decision": "held",
  "reason": "One runner passed. Repeat on the second runner.",
  "runs": {
    "baseline": {"execution_id": "build-1042-1", "start_time": "2026-12-22T08:01:00Z"},
    "candidate": {"execution_id": "build-1043-1", "start_time": "2026-12-22T08:17:00Z"}
  }
}
```

- Supply the real lowercase SHA-256 digest of the workload and the exact start times from the two outcome reads. IDs use the execution ID format. Revisions use the outcome label format and must differ.
- For `outcomes`, both executions must be distinct, ended and evaluated by this reporter on the same task and evaluator version. Each revision must match that run's `config_version`. ELIDA snapshots the two verdicts as `baseline_outcome` and `candidate_outcome`. The reporter is responsible for checking workload equivalence.
- Use `accepted`, `rejected`, `held` or `inconclusive`. For `kv_replay`, use the [offline evidence importer](https://github.com/zamorofthat/elida/blob/staging/benchmarks/kv-cache/README.md#import-matched-experiments) instead of `runs`. Diagnostics cannot be marked accepted.
- The five short annotations are required. Use at most 240 characters each, matching `[A-Za-z0-9][A-Za-z0-9 ._+,%()/=-]{0,239}`. Review them for sensitive information before submission. This character limit cannot detect a secret. Keep prompts, logs, traces, credentials and personal data out of these fields.
- Send at most 32 KiB of JSON. Unknown fields are rejected. Creation returns 201. A matching retry returns 200 and the original `recorded_at` even if the execution IDs have since been reused. A conflicting submission or unavailable or mismatched pair returns 409. Other input and authorization errors follow the outcome endpoint.
- Each experiment and its snapshots expire together under `storage.retention_days` measured from `recorded_at`. They can outlive the source sessions. The private evidence archive has its own retention rules.

### Read previous attempts

```sh
auth="Authorization: Bearer ${ELIDA_CI_REPORTER_KEY:?missing outcome key}"
curl -fsS -H "$auth" \
  'http://127.0.0.1:9421/control/experiments?problem_id=kv-burst-spill&limit=10'
```

GET returns `{"experiments":[...]}` in reverse insertion order, including rejected and incomplete work. The default limit is 20 and the range is 1–50. If `next_before` is present, pass its value as `before` with the same problem ID to read the next page. Empty history returns an empty array. Unknown or out-of-scope cursors also return an empty array. Query keys must be unique.

## Paired comparisons

`POST /control/comparisons` previews a report with the same protected reporter credential and client/evaluator scope as outcomes. Use the [local runner and example plan](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/README.md) to collect the evidence or supply a plan and explicit references from an existing evaluator. The endpoint reads one SQLite snapshot. It never invokes models or writes a decision.

### Collect evidence

Each compared outcome needs a `trial` object in the original outcome POST. Older verdicts remain readable and cannot be retrofitted with trial data. This example shows only the additional field.

```json
{
  "trial": {
    "workload_sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "repeat": 1, "budget": {"max_requests": 12, "max_duration_ms": 120000},
    "elapsed_ms": 2134, "isolation": "passed", "enforcement": "passed"
  }
}
```

Use positive integer budgets and elapsed milliseconds. The runner measures task duration separately from session idle time. The reporter attests to identity, workload, evaluator and safety checks. The server checks the ended session's client, start time, request count, recorded failover events, and the immutable claims. A recorded failover makes the run ineligible for model attribution.

### Preview and archive

Send the plan fields shown in the runner guide plus a `pairs` array. The body limit is 32 KiB. Specify 1–64 unique task/repeat combinations in the plan, calculated as the number of distinct tasks multiplied by `repeats`. Each repeat is numbered from one. A pair entry includes a reference for each side.

```json
{
  "task_id": "compile", "repeat": 1,
  "baseline": {"execution_id": "run-a-1", "start_time": "2026-12-22T08:01:00Z"},
  "candidate": {"execution_id": "run-b-1", "start_time": "2026-12-22T08:17:00Z"}
}
```

The server rejects duplicate slots, reused execution IDs, unknown tasks and identical revisions. Use the full timestamps from outcome reads. A missing slot or null reference stays in the denominator. The response contains one pair per planned slot in task and repeat order. Both sides must match the task, workload, evaluator version, repeat, budget and expected revision. Unavailable, stale, pending, inconclusive, mismatched and over-budget runs remain visible as unknown pairs. An unavailable execution looks the same across reporter scopes.

Only matched, conclusive pairs contribute to `wins`, `losses`, `passed`, cost and timing. A win changes failed to passed. A loss changes passed to failed. A pair with equal verdicts is unchanged. The report returns both scores when available. Cost per success divides all matched spend, including failed attempts, by passes for that side. It is null with zero passes or any missing cost. `cost_known` counts priced trials. P95 uses nearest rank over matched task durations. Signed changes subtract baseline from candidate. Cost, latency and optional score changes are descriptive and do not independently decide acceptance.

The first applicable status wins.

| Status | Condition |
|---|---|
| `disqualified` | Either matched identity reports a skipped or failed safety check or weaker enforcement |
| `incomplete` | One or more planned pairs are unknown |
| `insufficient` | Fewer than three paired repetitions per task |
| `regression` | At least one pass became a failure |
| `no_success` | The candidate passed no tasks |
| `ready_for_review` | The evidence clears those checks and still requires human review |

Three repetitions are a minimum coverage rule. The report provides no statistical confidence guarantee. Independent inputs, workload representativeness and operational thresholds remain the reviewer's responsibility.

To preserve a decision, POST an [experiment](#record-a-decision) with `source` set to `comparison`. Replace `runs` with `comparison` containing the expanded plan, including the references. Use its workload digest and two distinct revision labels from the same field on both sides (agent, agent version, model or configuration version). Omit the preview report. ELIDA recomputes `comparison_report` in the insert transaction, rejects `accepted` with HTTP 409 unless the result is `ready_for_review`, and preserves that snapshot for subsequent reads and retries. Held, inconclusive and rejected decisions can preserve incomplete evidence. No operation changes policy or deploys a revision.

## Recommendation review (experimental, opt-in)

ELIDA records recommendations, approvals for a limited canary, and follow-up checks. The operator controls deployment, measures exposure, and performs any rollback. No API action changes live traffic, policy, prompts, models or configuration. A reviewer key authorizes an attestation. It cannot prove who held the key or how much traffic moved.

### Configure a reviewer

Extend one [outcome reporter](#configure-one-evaluator) entry. Keep the reviewer secret with the human reviewer and out of the agent, optimizer and evaluation jobs.

```yaml
control:
  outcome_reporters:
    - client: build-team
      name: ci
      key: "${ELIDA_CI_REPORTER_KEY}"
      reviewer: release-owner
      reviewer_key: "${ELIDA_REVIEWER_KEY}"
```

Configure both reviewer fields or omit both. The key must be distinct from all proxy, administrator, reporter and other reviewer keys. Both roles are scoped to the configured client and evaluator. Neither credential grants administrator access. Use the protected control listener with the appropriate bearer key.

| Method and route | Reporter | Reviewer |
|---|---|---|
| GET `/control/experiments?problem_id=build` | Read | Read |
| POST `/control/experiments`, POST `/control/comparisons`, GET or POST `/control/outcomes` | Allowed | Denied |
| POST `/control/recommendations` | Submit | Denied |
| GET `/control/recommendations?proposal_id=cost-1` | Read | Read |
| POST `/control/recommendations/review` | Denied | Decide |

### Submit a proposal

Use the [offline optimizer workflow](https://github.com/zamorofthat/elida/blob/staging/benchmarks/agent-outcomes/README.md#offline-recommendations) or provide the same structured record from another optimizer. The optimizer name is a label supplied by the reporter. Never execute instructions from an experiment or a proposal.

```json
{
  "proposal_id": "cost-1",
  "problem_id": "build",
  "optimizer": "paired-v1",
  "objective": "cost",
  "rollback_revision": "r1",
  "candidate_revision": "r2",
  "evidence": {
    "experiment_id": "cost-test-1",
    "recorded_at": "2026-12-22T21:13:00.123456789Z"
  }
}
```

Copy `recorded_at` exactly from the cited experiment. The cited problem and scope must match. The rollback must be one of its revisions, and the candidate must be different. A negative result can motivate a new candidate. The candidate requires its own qualifying comparison before approval.

POST creates a pending proposal and returns 201 with a server-issued `submitted_at`. Preserve it to identify this instance on every review. Identical retries return 200 with the current state. A conflicting write, stale timestamp or unavailable citation returns 409. An unavailable proposal returns 404. Recommendation and review requests accept one JSON object up to 4 KiB, with no extra fields. Evidence retention deletes the proposal and its decisions when any cited experiment expires.

### Review and verify

Use the reviewer key for all decisions. First read the pending record and inspect the original comparison independently. Confirm the rollback revision is deployable and the measured improvement warrants the operational risk. Then POST the explicit decision to `/control/recommendations/review`. The following values illustrate one approval.

```json
{
  "proposal_id": "cost-1",
  "submitted_at": "2026-12-22T21:20:00Z",
  "action": "approve_canary",
  "percent": 1,
  "comparison": {
    "experiment_id": "cost-test-1",
    "recorded_at": "2026-12-22T21:13:00.123456789Z"
  }
}
```

The server records reviewer identity and time. Every action requires the proposal ID and its original submission timestamp.

| Action | Current status | Additional fields | Result |
|---|---|---|---|
| `reject` | `pending` | None | `rejected` |
| `approve_canary` | `pending` | Qualifying comparison and integer `percent` from 1 through 5 | `canary_approved` |
| `stop` | `canary_approved` | None | `rollback_required` |
| `check_canary` | `canary_approved` | Fresh comparison and actual integer `percent` from 1 through 100 | `verified` or `rollback_required` |

A qualifying result is the latest [paired comparison](#paired-comparisons) for the same scope, problem, workload and revision labels. It must be recorded as `accepted`, be `ready_for_review`, and show improvement for the proposed objective. For `success`, require a failed-to-passed pair. For `cost` or `latency`, require a negative change in cost per success or p95 duration respectively. An unknown metric cannot establish improvement. The reviewer should inspect the other metrics for tradeoffs.

Approval and follow-up checks must both cite the newest matching comparison, even when the result would call for rollback. After a hold, rejection, inconclusive result or missed objective, every attempt supporting a positive decision must have started after that result was recorded. Reposting an earlier success under a new experiment ID cannot clear it. Use `stop` to request rollback without citing a comparison.

After a limited external rollout, run the same suite again. The evaluator version, task list and order, repeats, budgets, workload and both complete revision identities must match. Use fresh executions started after approval. Archive the new experiment, including any regression. Submit `check_canary` with that new citation and the observed exposure. A regression, missed objective, disqualification, incomplete comparison or exposure above the approved limit records `rollback_required` and calls for operator action. A stale or unrelated check returns 409. Use `stop` if a valid follow-up cannot be obtained. Verified means the supplied evidence passed review. Wider rollout requires a separate operator decision.

## Live session events

Open `GET /control/sessions/events` with a control API key in the Authorization
Bearer header or X-API-Key. This route requires control authentication even
on a local server. With control auth disabled it returns 403. The literal
path segment `events` is reserved here. Historical queries under
`/control/events` remain independent.

```sh
curl -N -H "Authorization: Bearer $ELIDA_CONTROL_KEY" \
  http://127.0.0.1:9421/control/sessions/events
```

The first SSE frame is `ready` with the current cursor. Each following data
event contains a UTC timestamp, type and `session_ref` (the first 16 bytes of
SHA-256 of the session ID, encoded as hex). This reference correlates reused
IDs and is unsuitable for authorization. The feed omits client headers, raw
session IDs, prompts, matches, tool arguments and response content.

| Event | Meaning |
|---|---|
| session_started | New session created |
| session_activity | Request tracking began |
| leg_switched | Failover succeeded, with configured backend names in from and to, and translated when true |
| risk_changed | Policy score changed, with the new risk_score |
| session_ended | Session end reported, including kill or timeout |
| session_resumed | Killed session resumed |

Save the SSE `id` after processing each frame. Send that exact value in
`Last-Event-ID` to resume after it. Heartbeats repeat the current cursor
during idle periods. A malformed cursor returns 400.

Replay is local to the process, including with Redis. Only the newest
65,536 events are available, for up to five minutes. After a restart, a
replica change, an expired or overwritten event, or a future cursor, a
`gap` frame supplies a new cursor. Refresh from `GET /control/sessions`
and reconcile incoming events with the snapshot. A slow reader can miss
events or disconnect without blocking inference.

## Session agreements

Use `session.agreement.mode` to compare eligible Anthropic Messages and
OpenAI Chat Completions requests with the first accepted offer in a session.

| Mode | Effect |
|---|---|
| `disabled` | Default. No agreement processing. |
| `audit` | Report differences and preserve existing forwarding and policy decisions. |
| `enforce` | Reject an expansion before forwarding. Check each outgoing leg, including translated and pinned requests. |

The original `observe: true` setting selects audit when mode is omitted.
An explicit mode wins. Global `policy.mode: audit` caps enforcement at
audit, including when the policy engine switches to audit at runtime.
Other policy rules still apply when only the agreement is in audit mode.

### Start in audit

Merge this example into your existing configuration. The fallback entry
authorizes the named client `alice` to use the backend `backup` with the
exact destination model `fb-model`. Configure backend credentials,
model substitution and cross-format failover separately.

```yaml
session:
  agreement:
    mode: audit
    models: ["claude-*", "gpt-*"]
    tools: ["Read", "Grep"]
    max_output_tokens: 4096
    disable_streaming: false
    fallback_models:
      alice:
        backup: fb-model
```

The first eligible offer that passes request policy establishes the
session's model, initially routed backend, tool names and schema hashes,
streaming permission and output cap. The model must match both configured
agreement and backend patterns. The tool list intersects with the backend's
optional `supported_tools`. An omitted list permits all offered tools.
An empty list permits none. Backend `no_streaming` restricts streaming.
The smallest positive request, agreement, backend output or context limit
wins. Omitting a previously required finite output cap counts as expansion.

### Enable enforcement

Use one ELIDA process with an in-memory session store, named proxy keys
and an explicit, unambiguous session header. Configure clients to send
the configured header or X-Claude-Code-Session-Id with a safe ID of up
to 64 characters. Shared proxy keys, trusted-network bypass, generated
IDs and conflicting headers do not establish ownership. Redis supports
audit and persistence only. No distributed first-writer guarantee exists.

Switch to `mode: enforce` after reviewing findings. The first rejected
offer cannot establish terms. Subsequent requests may narrow their offer.
Adding a tool, changing its schema or expanding another capability requires
a new authorized session. There is no in-session renegotiation endpoint.

A fallback needs its own key and an explicit mapping for this client.
ELIDA checks the translated model, tool schemas, streaming, requested
output and estimated context fit. An incompatible destination is skipped.
A revoked pin can return to the original backend. A denied offer returns
HTTP 403 with `error.type` set to `out_of_terms_call`, a field and a reason.
This gate covers the two chat APIs, not direct tool execution, WebSockets
or other inference endpoints.

### Inspect decisions

Session details and saved history expose `agreement` and
`last_terms_finding` when available. The v1 agreement hash covers Go JSON
with the hash field omitted. Schema fingerprints normalize object key order.
Arrays retain order and numeric spelling matters. Duplicate keys, missing
offers, unsupported tool forms, more than 256 tools and model or tool names
over 256 bytes produce an invalid-offer finding.

Subscribe to the authenticated live stream for `terms_agreed` and
`out_of_terms_call`. With SQLite storage configured, look up the same
events under `/control/events`. Findings include a reason such as
`tool_added`, `schema_changed` or `destination_limit` and an action of
`audit` or `deny`. Tool references use the SHA-256 digest of the name.
The agreement hash is available when terms exist. The events contain
no prompts, raw schemas or tool arguments. A reused session ID starts a
fresh agreement after the previous lifetime ends.
