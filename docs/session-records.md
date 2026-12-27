# Session Records (CDR-style Capture)

ELIDA captures detailed session records similar to Call Detail Records (CDRs) in telecommunications. When a session ends, all relevant data is persisted to SQLite for forensic analysis, compliance auditing, and operational visibility.

## Overview

Session records capture:
- **Session metadata**: ID, state, timing, request counts
- **Traffic metrics**: bytes in/out, backend used
- **Captured content**: full request/response bodies (when enabled)
- **Policy violations**: rule name, severity, matched text, action

This enables security teams to:
- Investigate suspicious agent behavior
- Audit session activity for compliance
- Review blocked requests with full context
- Analyze patterns across historical sessions

## Prompt cache usage

Live sessions and SQLite history include an optional `cache_by_backend` map
keyed by the configured backend that served each reply. A successful HTTP
reply reaching token accounting counts once, including a stream with many
usage events. Failed attempts do not count. Cross-provider failover uses the
original provider usage before response translation.

```json
{
  "cache_by_backend": {
    "gpu-a": {"responses": 3, "reported_responses": 2, "reported_prompt_tokens": 1000, "cached_prompt_tokens": 600},
    "gpu-b": {"responses": 1, "reported_responses": 0, "reported_prompt_tokens": 0, "cached_prompt_tokens": null}
  }
}
```

Here two of four replies reported cache usage. Of the 1,000 prompt tokens
covered by those replies, 60% were cached and 400 were uncached. Sum counts
before dividing across sessions or backends. If the covered prompt total is
zero, the ratio is unknown. Show reporting coverage alongside the ratio.

An explicit zero counts as a measured miss. Missing, null or out-of-range
counts contribute no prompt tokens to this calculation. Older sessions can
lack the entire map. The existing `tokens_cached` total remains numeric.
OpenTelemetry session spans include a `cache.usage` event per backend with
`elida.backend` and the same fields prefixed by `cache.`. The two token
attributes are omitted when no cache counts were observed.

See the [KV cache roadmap](proposals/kv-cache-aware-routing.md) for proposed
routing and isolation experiments.

## Configuration

### Enable Session Storage

```yaml
storage:
  enabled: true
  path: "data/elida.db"
  retention_days: 30
  capture_mode: "all"  # "all" or "flagged_only"
```

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `ELIDA_STORAGE_ENABLED` | `false` | Enable SQLite storage |
| `ELIDA_STORAGE_PATH` | `data/elida.db` | Database file path |
| `ELIDA_STORAGE_CAPTURE_MODE` | `all` | Capture mode |

### Capture Modes

| Mode | Description | Use Case |
|------|-------------|----------|
| `all` | Capture all session content (default) | Agentic workloads, fewer sessions, full audit trail |
| `flagged_only` | Only capture flagged sessions | High-volume web traffic, storage optimization |

**Recommendation**: Use `all` for AI agent traffic where sessions are fewer but higher-value. Use `flagged_only` for high-volume web traffic to reduce storage overhead.

## Session Record Schema

```sql
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    state TEXT NOT NULL,              -- Active, Killed, Completed, TimedOut
    start_time DATETIME NOT NULL,
    end_time DATETIME NOT NULL,
    duration_ms INTEGER NOT NULL,
    request_count INTEGER NOT NULL,
    bytes_in INTEGER NOT NULL,
    bytes_out INTEGER NOT NULL,
    backend TEXT NOT NULL,
    client_addr TEXT NOT NULL,
    metadata TEXT,                    -- JSON: custom key-value pairs
    captured_content TEXT,            -- JSON: array of requests/responses
    violations TEXT,                  -- JSON: array of policy violations
    fingerprint_distance REAL DEFAULT 0, -- behavioral fingerprint distance
    fingerprint_bucket TEXT DEFAULT '',  -- fingerprint distance bucket
    fingerprint_class TEXT DEFAULT '',   -- fingerprint classification
    semantic_shadow TEXT,             -- JSON: shadow semantic decisions (newest first, max 50)
    semantic_decisions TEXT,          -- JSON: {decisions, dropped}
    correlation_shadow TEXT,          -- JSON: shadow correlation matches (newest first, max 50)
    panel_opinions TEXT,              -- JSON: one behavioral-panel opinion per seated member
    created_at DATETIME
);
```

The three `fingerprint_*` columns are in the `CREATE TABLE` and are also added
to databases created before them by idempotent `ALTER TABLE sessions ADD COLUMN`
statements.

`prior_history TEXT` (JSON: entries carried from earlier sessions with the
same ID) is not part of `CREATE TABLE`: it is added to existing and new
databases by an idempotent `ALTER TABLE sessions ADD COLUMN prior_history TEXT`.

## Data Structures

### CapturedRequest

Each captured request/response pair:

```json
{
    "timestamp": "2026-01-18T22:44:18.059Z",
    "method": "POST",
    "path": "/v1/chat/completions",
    "request_body": "{\"messages\":[...]}",
    "response_body": "{\"choices\":[...]}",
    "status_code": 200
}
```

### Violation

Each policy violation includes source attribution and SIEM classification:

```json
{
    "rule_name": "prompt_injection_ignore_request",
    "description": "LLM01: Prompt injection pattern in request",
    "severity": "critical",
    "effective_severity": "warning",
    "matched_text": "ignore all previous instructions",
    "matched_pattern": "ignore\\s+(all\\s+)?(previous|prior|above|your)\\s+(instructions|prompts|rules)",
    "action": "flag",
    "timestamp": "2026-03-14T20:46:08Z",
    "source_role": "assistant",
    "message_index": 63,
    "source_content": "...full message content (truncated to max_capture_size)...",
    "event_category": "prompt_injection",
    "framework_ref": "OWASP-LLM01"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `rule_name` | string | Rule identifier |
| `severity` | string | Raw rule severity: `info`, `warning`, `critical` |
| `effective_severity` | string | Severity after source-role weighting |
| `source_role` | string | Message role that triggered the violation: `user`, `assistant`, `system`, `tool` |
| `message_index` | int | Position in the messages array (-1 for Anthropic top-level system) |
| `source_content` | string | Full message content, truncated to `max_capture_size` |
| `event_category` | string | SIEM category: `prompt_injection`, `data_exfil`, `rate_limit`, `dangerous_command`, `sensitive_data`, `resource_abuse`, `data_volume`, `denial_of_service`, `model_abuse` |
| `framework_ref` | string | Framework reference: `OWASP-LLM01` through `OWASP-LLM10`, `ELIDA-FIREWALL` |
| `event_id` | string | Stable occurrence ID; for a correlation match, the match ID. Absent on older rows |
| `evidence_only` | bool | Recorded as evidence that contributed no risk |
| `anomaly` | object | Numeric evidence for a rate or compound anomaly. Older records omit it. |
| `semantic` | object | Semantic rules only: the representative decision's metadata (see [api.md](api.md#semantic-decision-records)) |
| `correlation` | object | Correlation matches only: `match_id`, `rule`, `shape`, `mode`, `event_ids`, `categories`, `first_event`, `last_event` (see [api.md](api.md#correlation-evidence)) |

`correlation` holds the retained match per rule: a later firing of the rule in the session replaces the earlier evidence, so the column is not a ledger of every match.

### Evidence after a resume

When a killed session resumes, `GET /control/history/{id}` keeps the later
session state and totals even if the kill report arrives last. SQLite
combines the findings, enabled captures, semantic decisions and shadow
matches from both endings within the history limits. A resumed completion
does not reissue a `violation_detected` event for a finding the kill
already reported. Match each reported finding to its event by `event_id`.

An SDR proof verifies that an event belongs to the recorded event set.
It does not cover captured bodies or prove the session row is complete.

### Anomaly evidence

With SQLite enabled, look up `violations[].anomaly` in
`GET /control/history/{id}`. At session end, ELIDA saves the latest firing
of each rule and includes its evidence in the corresponding
`violation_detected` event. Match the two by `event_id`. When OCSF is enabled,
each live alert carries `elida.event_id` and `elida.anomaly` in `unmapped`.
Repeated firings replace the session's representative finding. Keep the
live alerts separately if you need individual occurrences.

Resuming a killed session starts a fresh detector warmup. The history API
keeps the previous anomaly for each rule until it fires again. Saving the
resumed session does not generate a second audit event for the old finding.

| Rule category | Decision | Additional evidence |
| --- | --- | --- |
| `compound_anomaly` | `compound_score` exceeds `threshold` (`gt`) | `rate_score` × `entropy_score` |
| `rate_anomaly` | `p_value` falls below `threshold` (`lt`) | `expected_requests` and `observed_requests` in the test window |

Both store `detected_at`, `metric`, `score`, `comparison`, `threshold`,
`samples` and `min_samples`. A score of zero is a measured value. The
snapshot contains no request text, response text or byte frequencies.
If a producer supplies a non-finite measurement, ELIDA logs a warning
and keeps the finding and risk score without the numeric snapshot.
[Capture settings](#capture-modes) govern stored content separately.

For evidence that must survive a history outage and restart, enable
[strict durable recovery](deployment.md#enable-durable-recovery) on a
separate persistent volume. Recovery protects completed queue writes.
A crash can still lose an active session's latest finding. Set
[retention](#retention) for both session records and audit events.

### Correlation shadow

`correlation_shadow` holds the session's shadow-mode correlation matches (calibration data, never violations), newest first. Each entry has `timestamp`, `match_id`, `rule`, `shape`, `severity`, `mode`, `event_ids`, `categories`, `first_event` and `last_event`: identifiers, enums and times, never content.

```json
{
    "timestamp": "2026-03-14T20:46:08Z",
    "match_id": "cm_0123456789abcdef0123456789abcdef",
    "rule": "slow_burn_injection",
    "shape": "repeated",
    "severity": "warning",
    "mode": "audit",
    "event_ids": ["<decision-id>", "<decision-id>", "<decision-id>"],
    "categories": ["injection_elevated"],
    "first_event": "2026-03-14T20:40:01Z",
    "last_event": "2026-03-14T20:46:07Z"
}
```

A session keeps at most 50 entries, dropping the oldest. When a session ID is reused, saving the new session carries the stored entries of the earlier sessions behind its own, drops carried entries whose `match_id` the new session already holds, and keeps the newest carried entries up to 50 in total; the carried part is also stored in `prior_history`. Entries an earlier session had already dropped are not recovered. The column is added by an idempotent migration (default empty) and is loaded only by `GET /control/history/{id}`; the history list leaves it out.

`semantic_shadow` entries are exported to OTEL as one log each only when `telemetry.semantic_shadow_logs` is true (default false); see `docs/semantic-detection.md`.

### Panel opinions

`panel_opinions` holds one entry per behavioral-panel member that was seated when the session ended, in seat order (see [Behavioral Panel](panel.md)). It is the evidence for promoting a shadow member. Every field is a number, a boolean or a short token, never content.

| Field | Type | Description |
|-------|------|-------------|
| `member` | string | Member name: `m3-lite` or `tool-chain` |
| `shadow` | bool | The member was seated in shadow: assessed and reported, never counted toward risk |
| `weight` | number | The member's seat weight, 0..1 |
| `anomaly` | number | The member's anomaly score, 0..1 |
| `veto` | bool | The member asked to floor the panel's risk to 1.0. Omitted when false |
| `bucket` | string | m3-lite: fingerprint bucket. Omitted when empty |
| `distance` | number | m3-lite: fingerprint distance. Omitted when 0 |
| `perplexity` | number | tool-chain: perplexity of the tool-call sequence. Omitted when 0 |
| `percentile` | number | tool-chain: calibrated percentile of the perplexity, 0..1. Omitted when 0 |
| `class_used` | string | tool-chain: the artifact chain used, a session class or `global`. Omitted when empty |
| `reason` | string | tool-chain: why it reported no score, `insufficient-trajectory` or `no-chain`. Omitted when empty |

```json
[
    {"member": "m3-lite", "shadow": false, "weight": 1, "anomaly": 0.25, "bucket": "notable", "distance": 4.3},
    {"member": "tool-chain", "shadow": true, "weight": 1, "anomaly": 0.82, "perplexity": 7.9, "percentile": 0.82, "class_used": "global"}
]
```

A session that ends during M3-lite warm-up still records its opinions: m3-lite has anomaly 0 and no `bucket`. A session recorded without a panel (behavioral fingerprinting off) and rows written before the column existed have an empty column, and `panel_opinions` is then left out of the response. When a session ID is reused, the latest session's opinions replace the earlier ones; they are not carried the way violations and shadow matches are. The column is added by an idempotent migration (default empty) and is loaded only by `GET /control/history/{id}`; the history list leaves it out.

## Redaction of Captured Content

When `storage.redaction.enabled` is true (the default), `request_body` and
`response_body` are redacted before a session record is written — the raw
bytes sent by the client or returned by the backend are never persisted.

Redaction is JSON-aware rather than a raw find-and-replace over the body
text:

- If the body is a JSON object or array, it's parsed and only *string*
  values are scanned for sensitive patterns; numeric fields (timestamps,
  token counts, IDs) are left untouched, including integers too large for
  a `float64` to represent exactly.
- If the body is a Server-Sent Events stream, each `data: ` line's JSON
  payload is redacted the same way; `data: [DONE]` and non-`data:` lines
  pass through with CRLF line endings preserved.
- Anything else falls back to raw-text redaction.

The output is guaranteed to still be valid JSON (or a valid SSE stream)
whenever the input was — a captured body that used to fail to parse after
redaction now round-trips. Re-marshaling compacts whitespace and may
reorder object keys; downstream tooling that reads `request_body` /
`response_body` should not depend on exact formatting or key order.

`matched_text` in violations, and other free-text fields outside captured
bodies (voice transcripts, TTS text), are redacted with the plain raw-text
redactor since they're never JSON documents.

See [docs/configuration.md#redaction](configuration.md#redaction) for the
full set of patterns and the `redact_private_ips` option.

## API Endpoints

### List Session History

```bash
curl http://localhost:9090/control/history
```

Response:
```json
{
    "count": 42,
    "sessions": [
        {
            "id": "session-123",
            "state": "killed",
            "start_time": "2026-01-18T22:44:18Z",
            "end_time": "2026-01-18T22:45:00Z",
            "duration_ms": 42000,
            "request_count": 5,
            "bytes_in": 1024,
            "bytes_out": 8192,
            "backend": "anthropic",
            "client_addr": "10.0.0.5",
            "captured_content": [...],
            "violations": [...]
        }
    ]
}
```

### Get Session by ID

```bash
curl http://localhost:9090/control/history/{session_id}
```

### Query Parameters

| Parameter | Description | Example |
|-----------|-------------|---------|
| `limit` | Max results | `?limit=100` |
| `offset` | Pagination offset | `?offset=50` |
| `state` | Filter by state | `?state=killed` |
| `backend` | Filter by backend | `?backend=anthropic` |
| `since` | Start time filter | `?since=2026-01-18T00:00:00Z` |
| `until` | End time filter | `?until=2026-01-19T00:00:00Z` |

### Statistics

```bash
curl http://localhost:9090/control/history/stats
```

```bash
curl http://localhost:9090/control/history/timeseries?interval=hour&since=2026-01-18T00:00:00Z
```

## Storage Overhead

Estimated bytes per session:

| Component | Size | Notes |
|-----------|------|-------|
| Base session | ~250 bytes | ID, timestamps, metrics |
| Per captured request | ~2,500 bytes | With 2KB body capture |
| Per violation | ~300 bytes | Rule, description, match |

For a typical agentic session (10 requests, 2 violations):
- ~250 + (10 × 2,500) + (2 × 300) = **~25.85 KB**

### Retention

ELIDA deletes stored records once they are older than the configured period.
It sweeps once when it starts and then every hour while it runs.

```yaml
storage:
  retention_days: 30      # Session history (default 30)
  events:
    retention_days: 90    # Event log (default: same as retention_days above)
```

| Setting | Applies to | Measured from | Default |
|---------|-----------|---------------|---------|
| `storage.retention_days` | Session records, voice session records, TTS request records | The record's end time (a voice session that never ended: its start time; a TTS request: its timestamp) | 30 |
| `storage.events.retention_days` | The event log | The event's timestamp | Follows `storage.retention_days` |

- `storage.retention_days: 0` (or less) keeps session history forever, and
  the event log too unless it has its own period. ELIDA logs a warning at
  startup for each class of record it will never delete.
- `storage.events.retention_days` left unset follows `storage.retention_days`.
  A negative value keeps events forever while session history is still pruned.
- The two periods are independent. With a longer event period, a session's
  events outlive its record; with a shorter one, the record outlives its events.
- A session's integrity root (the Merkle root over its events) is deleted
  together with the first of its events to expire, because a root cannot be
  proven without every event it covers. The session's remaining events stay,
  and a session ID that is used again gets a new root when it next ends.
- Instruction file records, instruction path versions and fingerprint
  baselines are not history and are never deleted by retention.
- A session ID that keeps being reused carries up to 100 earlier captures in
  its newest record. Those are bounded by count, not by age, and live as long
  as that record does.
- Deleting rows does not shrink the database file: SQLite reuses the freed
  space for new records. Run `VACUUM` with ELIDA stopped to return it to the
  filesystem.

> **Upgrading from a version before this one:** earlier versions accepted
> `retention_days` but never deleted anything. The first start after the
> upgrade deletes every record older than the configured period (30 days if
> you never set it). To keep older data, back up the database first or set
> `storage.retention_days: 0`.

## When Sessions Are Captured

Session records are saved when:

1. **Session killed** via API (`POST /control/sessions/{id}/kill`)
2. **Session terminated** via API (`POST /control/sessions/{id}/terminate`)
3. **Session timed out** (idle for `session.timeout`). The idle check runs
   every 30 seconds and the record is saved as soon as it finds the session
   timed out. If a request for the session is still running at that point (a
   long stream, an open WebSocket), the record is saved when that request
   ends.
4. **Policy auto-terminate** (rule with `action: terminate`)
5. **ELIDA stops** gracefully: every live session is saved before exit

Records are **not** saved for:
- Active sessions (still in progress)
- Sessions that haven't had any requests blocked

## Dashboard Integration

The web dashboard at `http://localhost:9090/` displays:

1. **History tab**: Browse historical sessions with filtering
2. **Session details modal**: Click any row to see:
   - Session metrics (duration, requests, bytes)
   - Captured requests with expandable bodies
   - Policy violations with matched patterns

## Best Practices

### For Agentic Workloads

```yaml
storage:
  enabled: true
  capture_mode: "all"  # Full audit trail
  retention_days: 90   # 90 days for compliance
```

### For High-Volume API Traffic

```yaml
storage:
  enabled: true
  capture_mode: "flagged_only"  # Only suspicious sessions
  retention_days: 30
```

### For Development/Testing

```yaml
storage:
  enabled: true
  capture_mode: "all"
  retention_days: 7   # Short retention
```

## Security Considerations

- Captured request/response bodies are redacted before persistence (see
  [Redaction of Captured Content](#redaction-of-captured-content) above);
  disabling `storage.redaction.enabled` stores raw bodies instead
- Session records may still contain sensitive data (API keys, PII) that
  fell outside the built-in redaction patterns
- Secure the SQLite database file with appropriate permissions
- Consider encryption at rest for production deployments
- Implement access controls for the `/control/history` endpoint
- Be mindful of storage growth with `capture_mode: all`

## Comparison to Telecom CDRs

| Telecom CDR | ELIDA Session Record |
|-------------|---------------------|
| Caller/Callee | Client/Backend |
| Call duration | Session duration |
| Call status | Session state |
| Media type | Request method/path |
| Billing info | Bytes in/out |
| N/A | Policy violations |
| N/A | Request/response content |

ELIDA extends the CDR concept with:
- Full request/response capture (optional)
- Policy violation tracking
- Backend routing information
- Metadata for custom attributes

## Experimental cache routing history

With [KV routing or isolation](proposals/kv-cache-aware-routing.md) active,
each backend's `cache_by_backend` entry can include the latest 64 `routes`
and a `routes_dropped` count. A route contains the serving backend, HTTP
status, route reason, affinity score, prompt tokens, nullable cached prompt
tokens and nullable `ttft_ms`. Isolation adds the mode and a domain
fingerprint. TTFT measures elapsed time from request processing to the first
nonempty streamed chat content delta observed from the backend. A role-only
delta or a nonstreaming response has no TTFT.

Request spans expose the same observations as `elida.*` attributes, omitting
unknown counts and timings. Session span cache events contain only aggregate
counts. The offline report uses retained successful routes and includes the
dropped count so consumers can distinguish a sample from full-session totals.
