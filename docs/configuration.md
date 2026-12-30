# Configuration

ELIDA is configured via `configs/elida.yaml` or environment variables. See the
[proposed 1.x contract](stability.md) for stable settings and experimental exclusions.

The optional [enterprise controls](enterprise-controls.md) guide covers `control.auth.oidc`, `approvals`, `fleet` and `external_policy`. It includes separate manager and customer proxy configurations.

## Full YAML Reference

```yaml
# Proxy listener
listen: ":8080"

# Single backend (use this OR the backends block, not both)
backend: "http://localhost:11434"

# Multi-backend routing (see docs/ROUTING.md for details)
backends:
  ollama:
    url: "http://localhost:11434"
    type: ollama
    default: true
  openai:
    url: "https://api.openai.com"
    type: openai
    models: ["gpt-*", "o1-*"]
    api_key: ""  # Optional: inject API key server-side (enables keyless clients)
  anthropic:
    url: "https://api.anthropic.com"
    type: anthropic
    models: ["claude-*"]
    api_key: ""  # Optional: inject API key server-side
  groq:
    url: "https://api.groq.com/openai/v1"
    type: groq
    models: ["llama-*", "mixtral-*"]
    api_key: ""  # Optional: use GROQ_API_KEY env var instead
    model: ""    # Optional: model id substituted in ONLY when failover lands here
routing:
    methods:
      - header
      - model
      - path
      - default

# Failover (see "Failover" below; disabled by default)
failover:
  enabled: false
  max_retries: 2
  retry_delay: 100ms
  fallback_order: []      # e.g. [openai, anthropic] — set explicitly; see recommendation below
  preserve_model: true
  first_byte_timeout: 0   # e.g. 30s — a stream with no response by then has failed (0 = no limit)
  max_retry_after: 0      # e.g. 10s — a 429 asking to wait longer has failed (0 = never)

# Session management
session:
  timeout: 5m
  header: "X-Session-ID"
  generate_if_missing: true
  store: "memory"  # "memory" or "redis"

  redis:  # used with store: redis
    addr: "localhost:6379"
    password: ""
    db: 0
    migration_timeout: 5m  # first Redis upgrade, including any wait for another replica

  # Derive session identity from the body when neither header supplies it.
  derive_from:
    openai_user: true   # use the OpenAI `user` field (default true)
    body_path: ""        # optional dot-path, e.g. "metadata.conversation_id"
    body_paths: []       # more dot-paths, tried in order after body_path

  # Kill block configuration
  kill_block:
    # "duration"          — Block for a specific time after kill
    # "until_hour_change" — Block until the clock hour changes
    # "permanent"         — Until restart in memory, no key expiry in Redis
    mode: "duration"
    duration: 30m

# Control API and dashboard
control:
  listen: "127.0.0.1:9090"
  enabled: true
  auth:
    enabled: true
    api_key: "your-control-api-key"  # Or use ELIDA_CONTROL_API_KEY env var

# Proxy authentication (optional - secures the proxy endpoint)
proxy:
  auth:
    enabled: true
    api_key: "your-proxy-api-key"  # Or use ELIDA_PROXY_API_KEY env var
    trusted_networks: []           # CIDRs whose direct peers skip the API-key check

# Policy engine
policy:
  enabled: true
  mode: "enforce"        # "enforce" or "audit"
  preset: "standard"     # "minimal", "standard", "strict", "mcp", or "coding-agent"
  capture_flagged: true
  rules:
    - name: "high_request_count"
      type: "request_count"
      threshold: 100
      severity: "warning"
  suppress_rules: []     # Rule names to drop after merge (preset, custom, or generated)

# Storage (session history and capture)
storage:
  enabled: true
  capture_mode: "flagged_only"    # "flagged_only" or "all"
  max_capture_size: 10000         # Max bytes per request/response body
  max_captured_per_session: 100   # Max captured pairs per session
  redaction:
    enabled: true                 # PII/secret redaction on captured bodies (default true)
    redact_private_ips: false     # also redact loopback/RFC1918/link-local IPs (default false)
    patterns: []                  # custom patterns, appended after the built-in set

# WebSocket / Voice
websocket:
  enabled: false
  voice_sessions:
    enabled: true
    max_concurrent: 5
    protocols:
      - openai_realtime
      - deepgram
      - elevenlabs

# TLS
tls:
  enabled: false
  cert_file: ""
  key_file: ""

# OpenTelemetry
telemetry:
  enabled: false
  exporter: "otlp"          # "otlp", "stdout", or "none"
  endpoint: ""              # OTLP endpoint (e.g., "localhost:4317")
  service_name: "elida"
  insecure: true
  capture_content: "none"   # "none", "flagged", or "all"
  max_body_size: 4096       # Truncation limit for captured bodies
  semantic_shadow_logs: false  # Opt in: export shadow semantic decisions as OTEL logs (calibration data, max 50 per session)
```

## CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-config` | `configs/elida.yaml` | Path to config file |
| `-listen` | — | Override listen address (e.g. `:8082`) |
| `-validate` | `false` | Validate config and exit |
| `-version` | `false` | Print version and exit |

Priority: CLI flag > environment variable > config file.

## Environment Variables

These variables override supported settings. Defaults below refer to the
binary before loading the packaged YAML. Enable-only switches such as
`ELIDA_POLICY_ENABLED` act on `true`. Use YAML to disable them.
Set `session.timeout` and `session.redis.db` in YAML. The binary does
not read `ELIDA_SESSION_TIMEOUT` or `ELIDA_REDIS_DB`.

| Variable | Default | Description |
|----------|---------|-------------|
| `ELIDA_LISTEN` | `:8080` | Proxy listen address |
| `ELIDA_BACKEND` | `http://localhost:11434` | Single-backend URL. A nonempty `backends` map takes precedence. |
| `ELIDA_CONTROL_LISTEN` | `127.0.0.1:9090` | Control API address |
| `ELIDA_SESSION_STORE` | `memory` | Session store: `memory` or `redis` |
| `ELIDA_POLICY_ENABLED` | `false` | Enable policy engine |
| `ELIDA_POLICY_MODE` | `enforce` | Policy mode: `enforce` or `audit` |
| `ELIDA_POLICY_PRESET` | — | Policy preset: `minimal`, `standard`, `strict` |
| `ELIDA_STORAGE_ENABLED` | `false` | Enable SQLite storage |
| `ELIDA_STORAGE_CAPTURE_MODE` | `flagged_only` | Capture mode: `flagged_only` or `all` |
| `ELIDA_WEBSOCKET_ENABLED` | `false` | Enable WebSocket proxy |
| `ELIDA_TLS_ENABLED` | `false` | Enable TLS/HTTPS |
| `ELIDA_TLS_CERT_FILE` | — | Path to TLS certificate |
| `ELIDA_TLS_KEY_FILE` | — | Path to TLS private key |
| `ELIDA_TELEMETRY_ENABLED` | `false` | Enable OpenTelemetry |
| `ELIDA_REDIS_ADDR` | `localhost:6379` | Redis address |
| `ELIDA_REDIS_PASSWORD` | — | Redis password |
| `ELIDA_CONTROL_API_KEY` | — | API key for control API auth (auto-enables auth) |
| `ELIDA_PROXY_API_KEY` | — | API key for proxy auth (auto-enables auth) |

### Redis session state

With `session.store: redis` (`session.redis.*` above) a session is stored as one JSON
value per session. It carries the durable, content-free state: lifecycle
(`state`, `end_time`, `terminated`, `start_time`, `last_activity`), the
backend and client address, the session metadata map, request, byte and token
counters, the backends used (with per-backend request counts), the tool-call
count, per-tool call counts and the tool-call projection (tool name, type,
request ID and timestamp of the last 100 calls), failed backends, the
WebSocket flag and frame-counter fields, and both shadow lists
(`semantic_shadow`, `correlation_shadow`, at most 50 entries each, newest
first). The frame counters (`frame_count`, `text_frames`, `binary_frames`)
count messages read by the proxy in both directions, including those
subsequently blocked by policy.

A value is typically a few KB. The worst case is
roughly 70 KB: about 30 KB for 50 semantic shadow entries, 24 KB for 50
correlation shadow entries and 15.5 KB for 100 tool-call records (measured
with full-length decision IDs and 64-character model checksums).

Deliberately **not** stored: conversation messages and the system prompt
(`Messages`, `SystemPrompt`, `SystemPromptHash`), tool-call arguments and
results, and the rate-limit request window (`RequestTimes`). Failover replay of
conversation history therefore does not work across requests under Redis, and
the per-session request-rate limit stays per process: it is not persisted with
the session, so each replica counts only the requests it served (persisting it
is a follow-up). The mid-session system-prompt-change WARN cannot fire under
Redis, because the system-prompt hash it compares is not stored.

The session is written back at bounded points, not on every update: when each
proxied request or WebSocket connection ends, before a policy terminate, after
each asynchronous semantic delivery that recorded a shadow entry (never for
deliveries that recorded nothing, so at most one write per recorded shadow
decision), and every 5 minutes for requests still in flight.

Redis uses `WATCH` and a transaction to update each session. Concurrent
request saves merge changes to request counts, bytes, tokens, WebSocket
frame counts and cache accounting. They preserve the stored lifecycle,
including a concurrent kill or termination. A WebSocket save preserves
the routing pin and tool history recorded by HTTP requests sharing the
same session. Concurrent HTTP saves can still overwrite other fields,
including the two shadow lists. Run all replicas on the same version.

Active session keys expire `session.timeout` plus five minutes after the
last write. A kill stores its effective mode and duration, including any
per-kill override. Each write uses the longer of the normal key lifetime
and the time left until the block ends. A late accounting update preserves
the original deadline. `until_hour_change` uses the offset recorded at kill
time. Manager cleanup can remove an ended session once both its block and
the normal retention period have passed.

A `permanent` kill has **no Redis expiry**. It can survive ELIDA restarts
and consumes space until an eligible resume or administrative deletion.
A resume restores normal expiry and starts a new kill signal for requests
on each replica. Termination prevents resume. Redis persistence, eviction
settings and availability still determine whether Redis retains the data.

All replicas of a deployment must share the Redis database number and session
key prefix. Give independent deployments different databases or non-overlapping
prefixes. [Redis Pub/Sub ignores database selection](https://redis.io/docs/latest/develop/pubsub/#database--scoping),
so ELIDA includes both values in the channel. Allow `SUBSCRIBE` and `PUBLISH`
on `elida:kill:v2:<db>:<hex-prefix>`, where the suffix is the lowercase hex
encoding of the prefix bytes. For DB 0 and `elida:session:` the channel is
`elida:kill:v2:0:656c6964613a73657373696f6e3a`. Restrict channel access with
Redis ACLs. Each notification identifies a session by ID, start time and
resume count. A kill stops requests from that resume and earlier ones in
the same lifetime, so a replica can catch up after a missed notification.
A delayed kill cannot stop a later resume or a replacement session.

ELIDA waits for subscription confirmation at startup. A connection loss can
interrupt notifications even when the session store still accepts writes.
After resubscribing, each replica rechecks local sessions with batches of
up to 64 pipelined `GET` commands. If a record is missing or unreadable,
ELIDA stops the affected in-flight requests. A later successful lookup
can admit requests for an active session.
See [kill acknowledgements](api.md#kill-acknowledgements) before retrying a
failed control operation.

#### Upgrading Redis sessions

**Drain traffic before upgrading or rolling back across the v2 channel change.**
Grant the new channel permissions first. Older replicas use `elida:kill` and
cannot exchange live cancellation signals with v2 replicas. Upgrade all
replicas together, verify a kill across two replicas, then reopen traffic.
Remove the old channel permissions once rollback is no longer needed.

Stop writes on all replicas, back up Redis separately and record outstanding
blocks before upgrading. Use a dedicated, non-overlapping session key prefix.
Bring up the new replicas together. An older writer can reintroduce the old
expiry. Check outstanding blocks before reopening traffic, including after
a restore. ELIDA cannot recover records already expired or evicted by Redis.

On first startup, one replica scans Redis for sessions under the literal
key prefix, including records missing from the old index. It reads at most
64 documents per batch and reindexes killed sessions. Permanent kills lose
their expiry. Timed kills retain at least the remaining block time. Manager
cleanup handles kills with no recorded mode or end time. The repair preserves
the session contents. New session headers must be valid UTF-8.

Other replicas wait for the repair. A renewable 30-second lease allows a
peer to take over after a crash. Only a completed scan writes a persistent
marker scoped to the Redis database, session prefix and migration version.
Subsequent starts check this marker and skip the scan.

Allow `SCAN`, `PTTL`, `PERSIST` and `PEXPIRE` alongside the normal
transaction, session and pub/sub commands. `SCAN` visits the entire database.
For large or shared databases, increase `session.redis.migration_timeout`
(default `5m`, also used for zero) and allow enough time for startup probes.
The budget includes time waiting for another replica. An unreadable record,
failed repair or timeout stops startup. Fix the cause and restart. Retrying
from the beginning is safe.

Restore into an empty namespace. Never overlay legacy keys onto an upgraded
namespace that still has a completion marker. If older writers ran after the
upgrade, stop all replicas and remove only the migration marker before
restarting. Its binary key is the session prefix followed by one NUL byte
and `kill-ttl:v1`. Check outstanding blocks before allowing traffic.

## Secrets in Config: `${ENV}` Expansion and Auto Provider Keys

Config values can reference environment variables directly, and backend API keys can be picked
up automatically by convention, so secrets never need to be committed alongside `elida.yaml`.

### `${VAR}` expansion

`${IDENTIFIER}` references are expanded from the environment in five fields: `backend`,
`backends.<name>.url`, `backends.<name>.api_key`, `proxy.auth.api_key`, and
`control.auth.api_key`. Nowhere else — in particular, policy rule `patterns` are never expanded,
so a regex like `${HOME}$` is never mistaken for a secret reference.

```yaml
backends:
  openai:
    url: "https://api.openai.com"
    type: openai
    api_key: "${OPENAI_API_KEY}"
```

An unset variable is left as the literal `${VAR}` string (not silently emptied) and logs a
warning at startup, so a missing secret is visible immediately instead of failing mysteriously
downstream.

### Auto provider keys

If `backends.<name>.api_key` is left empty (or omitted), ELIDA looks it up automatically, in order:

1. `<NAME>_API_KEY` — the backend's own name, upper-cased, with non-alphanumerics replaced by
   `_` (e.g. backend `eu-llm` → `EU_LLM_API_KEY`).
2. The conventional variable for the backend's `type`: `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, or
   `MISTRAL_API_KEY`.

An explicit `api_key` (literal or `${VAR}`-expanded) always wins over both.

### Recommended pattern: keys in env, config in git

Keep `elida.yaml` free of secrets and safe to commit, with keys supplied entirely by the
environment:

```yaml
# elida.yaml — safe to commit
backends:
  primary:
    url: "https://api.openai.com"
    type: openai
    default: true
    # no api_key: picked up automatically from OPENAI_API_KEY
  nemotron:
    url: "https://integrate.api.nvidia.com/v1"
    type: openai
    # no api_key: picked up automatically from NEMOTRON_API_KEY
```

```bash
# .env / deployment secrets — never committed
OPENAI_API_KEY=sk-...
NEMOTRON_API_KEY=nvapi-...
```

See [`.env.example`](https://github.com/zamorofthat/elida/blob/main/.env.example) for the full list of variables ELIDA reads.

## Failover

**Disabled by default.** Failover was previously constructible only in tests and had no effect
on real traffic; it is now wired up automatically from config at startup — set
`failover.enabled: true` to turn it on.

```yaml
failover:
  enabled: true          # default: false
  max_retries: 2         # default: 2 — max failover hops per request before giving up
  retry_delay: 100ms     # default: 0 — delay before trying the next backend
  fallback_order:        # order to try backends in; see recommendation below
    - primary
    - secondary
  preserve_model: true   # default: true
  first_byte_timeout: 30s  # default: 0 (no limit) — see "What counts as a failure"
  max_retry_after: 10s     # default: 0 (never) — see "What counts as a failure"
  cross_format:            # see "Failing over to another API"
    enabled: false         # default: false
    allow: []              # backends that may receive translated traffic
```

When a request fails (see "What counts as a failure" below), ELIDA
retries it against the next backend in `fallback_order`. The retry preserves the original
request's conversation (its messages, and any system prompt) so the fallback backend sees the
same content the client sent — not just an empty prompt. When the session has recorded
conversation history (via the session APIs), that recorded history is used instead, giving the
fallback backend the fuller context accumulated across the session rather than just the single
failed request.

**Recommendation: always set `fallback_order` explicitly.** Backends not listed in
`fallback_order` are still eligible — they're simply tried last, in unspecified (map iteration)
order. For predictable failover, list every backend you want considered, in priority order.

### What counts as a failure

A backend has failed a request, and the request moves to a fallback, when nothing has reached the
client yet and one of these happens:

- a connection error or a timeout;
- a 5xx response;
- a 429 with no `Retry-After`;
- a 429 whose `Retry-After` is longer than `failover.max_retry_after`. Providers send `Retry-After`
  with their rate limits, so without this setting a rate-limited backend never fails over: the
  client receives the 429. With it, a short wait is still left to the client and a long one moves
  the session to a fallback. If no fallback can take the request, the client receives the
  provider's own 429 and `Retry-After`, not a failover error;
- for streaming requests, no response headers within `failover.first_byte_timeout`. This catches
  a backend that accepts the connection and then says nothing. The limit ends once the backend
  starts answering, so a long pause in the middle of a stream is not a failure. Non-streaming
  requests are exempt: their headers arrive only when the whole reply is ready, so a slow one is
  a model at work. Set it comfortably above the slowest start you expect, for example a local
  model that has to load before it answers. For a fallback of another API (see "Failing over to
  another API"), the same limit also covers the wait for the stream's first event, since ELIDA
  reads that event to tell a reply from an error.

Both settings are off by default.

### A fallback must be large enough

Set `context_window` (in tokens) on a backend to keep failover from sending it a conversation it
cannot hold. Without it, a request that is too large comes back from the fallback as a 400, and
the client receives that.

```yaml
backends:
  local:
    url: "http://localhost:1234"
    type: openai
    model: "qwen/qwen3-coder"
    context_window: 32000   # tokens; unset = unknown, treated as large enough
```

A fallback whose `context_window` is smaller than the request is passed over without being
contacted (logged as `failover skipped backend: request larger than its context window`). The same
check applies to a session pinned to a fallback: once the conversation outgrows the pinned
backend, its requests go back through normal routing.

The size of a request is an estimate. ELIDA scales the request's length by the tokens per byte the
provider last reported for the session, and before any reply has been counted it assumes four
bytes per token. It compares the prompt only: leave headroom in `context_window` for the reply.

### Fallbacks speak the same API unless you allow otherwise

By default failover only retries a request on a backend of the same API format as the one it was
first sent to: `anthropic` with `anthropic`, `ollama` with `ollama`, and every other type
(`openai`, `groq`, `mistral`, ...) with each other. A backend of another format is skipped (logged
as `failover skipped backend: different API format`) and never receives the request or the
client's credential. To let a session move to a backend of another format, see "Failing over to
another API" below.

Streaming requests fail over too, as long as the failure happens before anything has been sent
to the client; the fallback's stream is then relayed in its place. A stream that fails after it has started is not retried.

A same-format retry is addressed the way normal forwarding is: under the fallback's own base path,
with the fallback's own `api_key` when one is set, otherwise with the client's credential.

### A session stays on its fallback

Once a session has failed over, its later requests go straight to the fallback, not to the failed
backend first, until the session ends. The session detail (`GET /control/sessions/{id}`) reports the
backend it is pinned to as `pinned_backend`.

- If the pinned backend itself fails later, failover runs again from there and the pin moves to the
  backend that answered. That can be the original backend: a backend that failed earlier in the
  session is tried again, and `max_retries` counts the hops of one request, not of the session.
- A pin is ignored for a request the pinned backend cannot serve (no compatible model, or a
  conversation larger than its `context_window`).
- A pin to a backend of another API keeps the session's chat calls translated; see "Failing over
  to another API" for what happens to its other requests.
- To send a session back through normal routing, for example once the primary has recovered:

```bash
curl -X POST http://localhost:9090/control/sessions/{session-id}/unpin
```

`failed_backends` on a session is a record of what failed for it; it does not exclude a backend.

### Failing over to another API

With `failover.cross_format` on, a session can move between the Anthropic Messages API and the
OpenAI Chat Completions API: Claude Code can carry on against an OpenAI-compatible provider or a
local model when Anthropic is down, and an OpenAI client can carry on against Anthropic. ELIDA
translates each request on the way out and each reply, streamed or not, on the way back, so the
client keeps speaking its own API and never sees the difference.

```yaml
failover:
  enabled: true
  fallback_order: [anthropic, local]
  cross_format:
    enabled: true
    allow: [local]            # only these backends receive translated traffic

backends:
  anthropic:
    url: "https://api.anthropic.com"
    type: anthropic
    models: ["claude-*"]
    default: true
  local:
    url: "http://127.0.0.1:1234"
    type: openai
    api_key: "lm-studio"      # required, see below
    model: "qwen/qwen3-coder" # the model the fallback serves the session with
    context_window: 128000    # skip it for conversations that would not fit
    max_output_tokens: 8192   # cap the reply length a translated request asks for
    # max_tokens_field: max_completion_tokens   # for OpenAI models that reject max_tokens
```

A backend of another format is used only when all of these hold; otherwise it is skipped and the
log says which one failed:

- `cross_format.enabled` is true and the backend is named in `cross_format.allow`. Naming it is
  your approval for that provider to receive the session's conversation. A name in `allow` that is
  not a backend is a configuration error.
- The backend has its own `api_key`. A translated request is built from nothing: it carries
  `Content-Type`, `Accept`, `User-Agent: elida` and the backend's own credential (`x-api-key` and
  `anthropic-version` for an `anthropic` backend, `Authorization: Bearer` otherwise). The client's
  `Authorization`, `x-api-key`, `anthropic-beta` and every other header stay behind, so one
  provider's credential never reaches another. A local server that checks no key still needs one
  set; any value will do.
- The request is the chat call (`POST .../messages` or `POST .../chat/completions`). Nothing else
  can be translated.
- The backend is of type `anthropic` or OpenAI-compatible. The native `ollama` API is not
  translated; point an `openai`-type backend at Ollama's `/v1` endpoint instead.

The usual rules apply as well: the backend needs a compatible model (in practice, set `model`),
and a `context_window` large enough for the conversation. A translated request goes to
`/v1/chat/completions` or `/v1/messages` under the backend's base path (a base path that already
ends in `/v1` is not given a second one), and asks for at most `max_output_tokens` of reply, or
`context_window` when that is not set. The limit is sent as `max_tokens`; set
`max_tokens_field: max_completion_tokens` on a backend whose models only accept that name.

A backend of another API that refuses a translated request at the door (401, 403 or 404: a wrong
key, or no chat endpoint under its base path) or answers with something that is not a reply (a web
page, a stream with no reply in it, a stream nobody asked for, or, with `first_byte_timeout` set,
a stream that sends no event within it) is treated as failed. A session is
not moved to it and the next fallback is tried; a session already pinned to it fails over from it,
back to its own provider if that has recovered. A misconfigured fallback therefore shows up in the
log (`failover backend of another API gave no usable reply`), not as a confusing error in the
client about a credential that is not its own. Other refusals of the request itself (a 400, say)
are relayed in the client's error format, as they are for same-format failover.

**What does not survive translation.** The two APIs do not match exactly. What one cannot express
is left out and counted, never dropped silently: thinking blocks and the `thinking` option, prompt
caching markers (`cache_control`), server-side tools such as web search, documents, and options
with no counterpart. The counts are logged with each request (`request translated for a backend of
another API, with parts left out`) and kept on the session as `translation_dropped`. The session's
counts add up over the requests the fallback served, and an agent resends its conversation with
every request, so they grow faster than the conversation does. Text, system
prompts, images, tool definitions, tool calls and tool results are all carried across. The reply
names the model the client asked for, and token counts are the fallback's own.

**While a session is on a backend of another API**, its chat calls are translated straight to that
backend (see "A session stays on its fallback"). Other endpoints cannot be: for an Anthropic
client, `POST /v1/messages/count_tokens` is answered by ELIDA with the same estimate the
context-window check uses, and anything else gets a 404 in the client's own error format. (When
the pin does not hold for the request, for example a conversation that has outgrown the fallback's
`context_window`, these go to the routed backend like the chat calls do.) Model
listings and HEAD probes are forwarded without a session, as always. If the fallback fails in
turn, failover runs again, and a backend of the client's own format is sent the client's own
request, untranslated.

**Seeing it happen.** Each switch is logged and recorded on the session as an entry in
`failover_events` (`time`, `from`, `to`, `reason`, `translated`), returned by
`GET /control/sessions/{id}` and shown under "Backend Routing" in the dashboard's session detail,
together with what translation left out. When the session ends, the record is saved with it in
session history (`GET /control/history/{id}`, and the same section of the session detail), so it
outlives the session. It holds backend names, reasons, times and counts, no conversation content.

### `backends.<name>.model` — failover-only model rewrite

```yaml
backends:
  primary:
    url: "https://api.mymodel.com"
    type: openai
    models: ["gemma"]
    default: true
  fallback:
    url: "https://api.openai.com"
    type: openai
    model: "gpt-4"   # substituted in on failover only; normal routing is untouched
```

`backends.<name>.model` only takes effect when a request fails over onto that backend — it never
changes normal (non-failover) routing, nor the model a directly-addressed backend receives.

Different backends/providers use disjoint model catalogs (a `gemma` request can't be sent to an
Anthropic backend as-is), so failover must resolve a compatible model id for the target before
forwarding. Decision order:

1. **Explicit substitution** — `backends.<name>.model`, if set, always wins.
2. **Glob-compatible passthrough** — if the target's `models` globs match the original model id
   unchanged, it's forwarded as-is.
3. **Remap table** — otherwise, ELIDA's built-in model-family remap table (e.g. `gpt-4` ↔
   `claude-3-opus-20240229`) is consulted; the result is only accepted if it also matches the
   target's `models` globs, or the target declares no `models` at all (nothing to validate
   against).
4. **Skip loudly** — if nothing above resolves to a valid model for the target, that backend is
   skipped entirely (no request is ever sent to it), and failover moves on to the next candidate
   in `fallback_order`. This prevents forwarding an untranslated model id to a backend that
   can't understand it (previously a 400 from the target backend).

### When no backend can serve the request

If every candidate is skipped or fails, the client receives an error in its own API's format, with
a status its SDK treats as retryable, so the agent's own retry logic applies:

| Client API | Status | Body |
|------------|--------|------|
| Anthropic | `529` | `{"type":"error","error":{"type":"overloaded_error","message":"All backends unavailable (failover_exhausted)"}}` |
| OpenAI-compatible | `503` | `{"error":{"message":"All backends unavailable (failover_exhausted)","type":"server_error","param":null,"code":"failover_exhausted"}}` |
| Ollama | `503` | `{"error":"All backends unavailable (failover_exhausted)"}` |

The message always names `failover_exhausted`, which tells this error apart from a provider's own.
(Earlier versions answered every client with a `502` and ELIDA's own
`{"error":"failover_exhausted",...}` body.) The one exception is a rate limit that carries
`Retry-After`: see "What counts as a failure".

## Proxy Authentication

ELIDA supports optional API key authentication on the proxy endpoint to prevent unauthorized access.

### Configuration

```yaml
proxy:
  auth:
    enabled: true
    api_key: "your-secret-key"  # Or use ELIDA_PROXY_API_KEY env var
```

### Supported Auth Methods

| Method | Header | Example |
|--------|--------|---------|
| ELIDA API Key | `X-Elida-API-Key` | `X-Elida-API-Key: your-secret-key` |
| Bearer Token | `Authorization` | `Authorization: Bearer your-secret-key` |

### Security Features

- **Constant-time comparison** — Uses `crypto/subtle.ConstantTimeCompare` to prevent timing attacks
- **Header stripping** — ELIDA removes `X-Elida-API-Key` and, when proxy auth is enabled, bearer tokens matching a shared or named proxy key from HTTP requests, failover attempts and WebSocket upgrades. To send separate provider credentials, use `X-Elida-API-Key` for ELIDA and `Authorization` for the provider. A configured backend key still takes precedence on HTTP requests.
- **Health bypass** — `/health`, `/healthz`, `/ready`, `/readyz` bypass auth for load balancer probes

### Per-client keys (`proxy.auth.keys`)

By default every caller presents the same key, so ELIDA cannot tell callers
apart and two callers that send the same session ID share one session, its risk
score and its evidence. Per-client keys name the caller:

```yaml
proxy:
  auth:
    enabled: true
    keys:
      - name: team-a
        key: ${TEAM_A_KEY}
      - name: team-b
        key: ${TEAM_B_KEY}
```

A request that authenticates with one of these keys, by `X-Elida-API-Key` or as
a bearer token, is that client:

- Its session IDs are namespaced by the client's name: `team-a:<id>`, whatever
  `<id>` the caller chose or ELIDA derived. Two clients can never share a
  session, and killing one client's session does not touch another's.
- With no supplied or derived session ID, a keyed client normally gets one
  session per backend (`team-a:default-<backend>`). With KV routing enabled,
  `POST /v1/chat/completions` uses `team-a:default-kv-group:<group>` across
  the replicas of a configured KV group.
- The name is recorded on the session as the `client` metadata entry, which the
  control API returns with the session.

The shared `api_key` keeps working beside the keys. A request that uses it, or
that comes from a trusted network, carries no client name and keeps the session
IDs it always had, so adopting keys changes nothing for callers you do not give
one.

Validation rejects a name that is empty, longer than 64 characters or outside
`A-Z a-z 0-9 . _ -` (a colon would blur the client from the ID), two clients with
the same name or the same key, a key equal to the shared key, an empty key, and
keys set while `enabled` is false. Auth enabled with only `keys` and no shared
`api_key` is valid.

**What this does not fix.** A keyed caller can still send a new session ID on
every request and so start its own history again each time; risk is still kept
per session. Per-client keys stop callers colliding and make each one
attributable. They do not stop a caller resetting itself. Callers that
authenticate with the shared key or sit on a trusted network keep the original
weakness.

**Named WebSocket clients.** The configured session header takes precedence
over a safe `X-Claude-Code-Session-Id`. Handshakes have no body to derive an
ID from. Without either header, upgrades on `/v1/chat/completions` and its
`/ws` alias use the chat POST default. All other upgrades, including
`/v1/responses` and `/v1/realtime`, keep the selected backend's HTTP default
even in a KV group. For example, a block on `team-a:default-a` stops a
Responses upgrade on backend `a` and leaves backend `b` available.
Disabling session generation makes an ID mandatory (HTTP 403 when missing).
ELIDA stores the client name with the initial session record.

Before upgrading, drain existing WebSocket sessions and review blocks on
their old, unscoped IDs. They cannot be assigned automatically to a named
client. Shared-key and trusted upgrades retain their existing identity rules.

### Trusted Networks (`proxy.auth.trusted_networks`)

A CIDR allowlist whose **direct peers** skip the API-key check entirely. This lets un-keyed auxiliary agent calls (compression, title generation) work on a trusted network while the wider LAN still needs the key.

```yaml
proxy:
  auth:
    enabled: true
    api_key: "your-proxy-api-key"
    trusted_networks:
      - "127.0.0.1/32"    # loopback
      - "::1/128"         # loopback (IPv6)
      - "172.16.0.0/12"   # e.g. a private/container network
```

- **Direct peer only** — the trust decision looks at the TCP connection's remote address only. It never consults `X-Forwarded-For` or `X-Real-IP`, so a client can't spoof its way past auth by setting those headers.
- **Fail closed at startup** — an invalid CIDR in `trusted_networks` fails config validation rather than being silently skipped.
- **Empty list = no bypass** — if `trusted_networks` is unset or empty, nobody is exempt; auth behaves exactly as if the feature didn't exist.
- **Docker gateway gotcha** — a containerized ELIDA sees requests from a host-side client through the Docker bridge, so `r.RemoteAddr` is the bridge gateway (typically `172.17.0.1`), not the real client. Include the bridge subnet (e.g. `172.17.0.0/16`) if you want host-side calls exempted — but that also exempts every other container on the same bridge network.
- **Reverse-proxy deployment caveat** — trust is decided by the *direct* peer. If ELIDA sits behind a local reverse proxy (nginx, Envoy, a load balancer), all external traffic arrives at ELIDA with the reverse proxy's source IP — trusting loopback (or that proxy's IP) would exempt every external client, not just internal callers. Only use `trusted_networks` when ELIDA itself is the network-facing listener; behind a reverse proxy, rely on `proxy.auth.api_key` instead (and have the proxy enforce access control upstream).

A per-request `slog.Debug` line (`"proxy auth bypassed for trusted network client"`) is emitted whenever a request actually uses the bypass, so the effect is visible when debug logging is enabled.

### Backend API Key Injection (Keyless Clients)

ELIDA can inject API keys server-side, enabling keyless clients (SBC pattern):

```yaml
backends:
  openai:
    url: "https://api.openai.com"
    type: openai
    api_key: "sk-..."  # Injected into requests automatically
```

Clients connect to ELIDA without any API key. ELIDA injects the correct auth header based on backend type:
- **Anthropic**: `x-api-key: <key>`
- **OpenAI/Groq/Mistral**: `Authorization: Bearer <key>`

This is useful for:
- Public demos with rate limiting
- Internal services without credential distribution
- Multi-tenant setups with per-backend keys

## Redaction

ELIDA redacts sensitive data out of captured request/response bodies before
they're written to session history or emitted as OCSF events. Redaction is
on by default (`storage.redaction.enabled: true`).

### JSON-Aware Body Redaction

Captured bodies are redacted structurally, not by scanning raw bytes:

- **JSON object/array**: parsed, then only *string values* are scanned for
  sensitive patterns — numeric fields (`created`, `n_params`, token counts,
  etc.) are left untouched. Parsing uses `json.Number` so large integers
  (e.g. 19-digit snowflake IDs) survive byte-exact instead of being rounded
  through `float64`.
- **SSE streams**: each `data: ` line's JSON payload is redacted the same
  way; non-JSON payloads (`data: [DONE]`) and non-`data:` lines (`event:`,
  `id:`, `retry:`, blank lines) pass through unredacted-structure but still
  redacted with the raw-text redactor; original CRLF line endings are
  preserved.
- **Anything else** (non-JSON, non-SSE body): falls back to raw-text
  redaction, same as before.

**Guarantee**: a body that was valid JSON (whole-body or per SSE `data:`
line) comes out as valid JSON. Re-marshaling compacts whitespace and may
reorder object keys — the guarantee is *parseable and semantically intact*,
not byte-identical formatting.

Free-text fields that are never JSON documents — policy violation
`matched_text`, voice transcript text, TTS text, instruction-registry
content — are intentionally redacted with the raw-text redactor instead,
since there's no structure to preserve.

With redaction enabled, instruction file history keeps rule names, actions,
severity and hidden-character counts. It leaves each scan result’s
`matched_text` empty because the excerpt can omit context required by a
redaction pattern. This applies to new SQLite rows and to both
`GET /control/instructions` and `GET /control/instructions/{hash}`.
The endpoints check content and diffs against the current policy, including
older rows. A field that still matches is returned as `[REDACTED]` in full.
This avoids applying custom replacements twice. Reads leave the database
unchanged. Protect existing history and
backups according to the policy in force when they were captured. Disabling
redaction exposes any original excerpts still in those rows.

### Built-in Pattern Changes

Two of the built-in patterns were tightened to cut false positives observed
in production capture:

- **Credit card**: a 13-16 digit candidate is only redacted if it passes
  the Luhn checksum. Non-Luhn digit runs (order numbers, phone-adjacent
  digits, etc.) are left alone.
- **Phone (US)**: only matches when the digits carry phone formatting —
  parens, dashes, dots, or a `+1` prefix (e.g. `(555) 123-4567`,
  `555-123-4567`). A bare 10-digit number embedded in other text (a unix
  timestamp, an ID) is no longer treated as a phone number.

### Private IP Handling

By default, loopback (`127.0.0.1`), RFC1918 private (`10.0.0.0/8`,
`172.16.0.0/12`, `192.168.0.0/16`), and link-local (`169.254.0.0/16`) IPs
are **not** redacted — in practice these are dev/internal addresses, not
PII. Set `storage.redaction.redact_private_ips: true` to restore the old
behavior (redact every IP-shaped match) for deployments where internal
addressing is itself sensitive.

```yaml
storage:
  redaction:
    redact_private_ips: true
```

Custom patterns (`storage.redaction.patterns`) are unaffected by any of the
above — they're appended after the built-in set and applied with the raw
regex/replacement you configure. See [docs/telco-controls.md](telco-controls.md#4-pii-redaction)
for the full built-in pattern table and custom-pattern examples.

## Policy Direction Split

ELIDA splits content policy rules by direction to prevent false positives from LLM conversation history while still catching real threats.

### How It Works

| Direction | Severity | Action | Purpose |
|-----------|----------|--------|---------|
| **Response** (AI output) | Critical | Block/Terminate | AI generating dangerous content is a real threat |
| **Request** (user input) | Critical | Flag | Conversation history may contain matching patterns; risk ladder escalates |

Request-side flags score **10.0 points** (critical severity) on the risk ladder. Repeated violations escalate automatically:

| Risk Score | Action |
|------------|--------|
| 5 | Warn |
| 15 | Throttle |
| 30 | Block |
| 50 | Terminate |

### Rule Suppression and Observe Mode

Two knobs shape which rules run and how much weight they carry, on top of
the local-overrides-default merge described above (a custom rule with the
same `name` as a preset rule replaces it).

| Field | Type | Description |
|-------|------|--------------|
| `policy.suppress_rules` | `[]string` | Rule names to drop after the merge. Works on preset rules, custom rules, and generated circuit-breaker rules alike. |
| `rules[].observe` | `bool` | Marks a single rule observe-only: it still flags and captures, but its action is forced to `flag` and it contributes nothing to the risk ladder. |

```yaml
policy:
  preset: standard
  suppress_rules: [destructive_file_ops, compound_anomaly]
  rules:
    - name: shell_execution
      type: content_match
      target: response
      patterns: ["bash\\s+-c\\s+"]
      severity: warning
      action: flag
      observe: true   # flag + capture only, never escalates the risk ladder
```

`mode: audit` is a true dry run on top of this: rule actions don't enforce
and the risk ladder is clamped to observe/warn, so audit mode can never
throttle, block, or terminate — even if individual rules or the risk
ladder would otherwise escalate.

### The `coding-agent` Preset

`policy.preset: coding-agent` is tuned for trusted coding agents (Claude
Code, Hermes, Cursor) whose legitimate output contains `bash -c`, `sudo`,
`rm -rf`, `curl | sh`, and whose tool loops look like high-rate bursts to
anomaly detectors. Structural rules (dangerous tool names/arguments,
credential-access tool calls, rate limits) enforce; content and
statistical heuristics (shell/privilege/destructive/exfil patterns,
prompt injection, PII, `rate_anomaly`, `compound_anomaly`) run in observe
mode. Nothing in the preset terminates a session. See
[docs/policy-rules-reference.md](policy-rules-reference.md) for the full
rule list.

```yaml
policy:
  preset: coding-agent
  circuit_breaker:
    enabled: true
    max_tool_fanout: 100   # agents legitimately expose 30+ tools
```

### Allowlisted Tools

Tools that bypass request-side content scanning. When the latest assistant message contains only allowlisted tools, the request skips policy checks entirely.

> **Note:** This key ships empty by default — no tools bypass scanning unless explicitly configured. The example below uses Claude Code's tool names; other agents (Hermes, Cursor, custom agents) must supply their own `allowlisted_tools` list matching their available tools. An empty allowlist is the secure default.

```yaml
policy:
  trust:
    allowlisted_tools:
      - "Read"
      - "Glob"
      - "Grep"
      - "Edit"
      - "Write"
      - "Agent"
```

Tools like `Bash` are intentionally excluded — they can execute dangerous commands and should be scanned.

The allowlist applies to the regex policy engine only. Semantic injection detection (`decision.*`) ignores it. An allowlisted tool's output, such as a `Read` of a README that carries an injection, is still assessed. That untrusted tool output is exactly what semantic detection exists to score.

## Semantic Injection Detection (`decision.*`)

The `decision` block in `configs/elida.yaml` documents every key inline. This
section covers the rules that span several keys. Known limits of the detector
itself are listed in [Semantic injection detection](semantic-detection.md#limitations).

### `decision.require_inline`

`true` fails startup unless the computed capability is `inline`: the model
loaded and verified, and the build has accelerated inference kernels. Those
kernels are gated to linux/amd64 built with `GOEXPERIMENT=simd`, so every other
target (arm64 included) reports `async_only` and fails the gate. With the gate
off, an `async_only` build never tries the inline lane: eligible windows go
straight to the async lane (admission reason `capability_async_only`). An unmet gate
fails startup whatever `decision.required` says, including when the model does
not load; the error names the architecture, whether SIMD kernels are compiled
in, and which builds can be inline.

The key is inert while semantic detection is off (`decision.enabled: false` or
`decision.mode: disabled`): no model is loaded, startup succeeds, and config
validation warns that `require_inline` has no effect. `/control/decision`
echoes the configured value as `require_inline`.

### `decision.max_concurrency` (default 4)

The physical inference worker pool, split into an inline lane and an async lane
that never share slots, so async backlog cannot take a worker the request path
needs. Async workers are 0 at 1, otherwise `max(1, max_concurrency / 4)`;
inline takes the rest:

| `max_concurrency` | inline | async |
|---|---|---|
| 1 | 1 | 0 (async continuation disabled) |
| 2 | 1 | 1 |
| 4 (default) | 3 | 1 |
| 8 | 6 | 2 |
| 16 | 12 | 4 |

At 1, a window that misses the inline lane is a coverage gap recorded with its
real capacity reason (`no_worker_available`, `deadline_spent`,
`inline_budget_spent`). A slot is not one CPU: one embedded inference used
about 4.7 CPUs of work per wall-clock second on an 8-core machine.

### Modes and when enforcement is refused

- **`enforce` requires a matching threshold set.** `decision.mode: enforce`
  with a `decision.threshold_set` that does not match the loaded model's
  threshold set is always a startup error, whatever `decision.required` says.
  Choose the matching threshold set, or run `audit`. `audit` with a mismatch
  starts, and `/control/decision` reports `threshold_set_matches: false`.
- **"Strict" enforcement means `decision.mode: enforce`.** Only `enforce` lets
  semantic violations drive the risk ladder to block or terminate.
  An inline finding is recorded before the request is forwarded, and the proxy
  then re-checks the ladder, so the request that carried the finding meets the
  ladder's action (the same `risk_threshold_exceeded` 403 as any later
  request). An async finding affects later requests only.
  `decision.inline_admission.broad_strict_mode` only widens which messages may
  try the inline lane; it does not change what a finding does.
- **`policy.mode: audit` caps `enforce` to `audit`.** Validation warns. The
  runner re-derives its effective mode whenever settings are applied, so a
  later `policy.mode: audit` saved through the dashboard or settings API caps
  `enforce` immediately, and switching back to `enforce` lifts the cap. (The
  WARN about a stale cap remains only where no decision configurer is wired,
  i.e. in tests.) While capped, `GET /control/decision` reports
  `mode: enforce`, `effective_mode: audit` and a `reason` that includes
  `capped by policy.mode=audit`. The policy engine's own mode still decides
  whether the ladder acts.
- **No policy engine caps `audit` and `enforce` to `shadow`.** With
  `policy.enabled: false` nothing can be recorded. Validation warns, the
  startup log gives the reason, and `/control/decision` reports
  `effective_mode: shadow` with reason `policy engine disabled`. Shadow is
  never capped, so it carries no such reason.
- **Audit evidence flags the session.** An `audit` finding (and any
  `injection_elevated` event, in `audit` or `enforce`) is recorded as an
  evidence-only violation. It adds no risk, but it makes the session flagged,
  so the session is persisted as a flagged session on every response and its
  captured content follows the flagged-content capture and export path. The
  evidence is visible on purpose. It never raises the session's maximum
  severity. Every export marks it: OTEL span events and logs carry
  `evidence_only`, OCSF findings carry `elida.evidence_only` with `severity_id`
  1 (Informational), and SQLite `violation_detected` rows carry
  `evidence_only`. The exported `elida.violations.max_severity` ignores it.
  Semantic violations also carry their decision metadata (never content) in
  every export; see [Telemetry](semantic-detection.md#telemetry).

### Changing decision settings at runtime

Only two groups of `decision` keys change at runtime, through the dashboard or
`PUT /control/settings` (and `/control/settings/local`); everything else needs
`elida.yaml` and a restart:

| Runtime (applied on save) | Restart-only (read-only at runtime) |
|---|---|
| `decision.mode` | `decision.threshold_set` |
| `decision.preprocessing.max_input_bytes` | `decision.elevated_threshold` |
| `decision.preprocessing.max_analysis_bytes` | `decision.inline_timeout_ms` |
| `decision.preprocessing.max_representations` | `decision.max_concurrency` |
| `decision.preprocessing.max_decode_depth` | `decision.max_inline_tokens` |
| `decision.preprocessing.max_expansion_ratio` | `decision.max_inline_windows` |
| | `decision.max_async_windows` |
| | `decision.async_queue_size` |

`decision.enabled`, `required`, `require_inline`, `provider`, `model_path` and
`endpoint` are not settings keys at all. `/control/decision` reports the
restart-only values in force under `limits`.

Guardrails:

- **Restart-only changes are refused.** A save that sets a restart-only key
  to anything but its value in force (the `elida.yaml` value, shown under
  `limits` at `/control/decision`) returns 400 with `problems` naming the
  key, and nothing is saved; the same body without that key succeeds.
  Omitting a key is never a change. A stale restart-only value already in
  `settings.yaml` (for example after `elida.yaml` changed) never takes effect
  and is logged at WARN at startup. It never blocks a save: a save may keep
  it (a dashboard round trip), drop it (a partial save that omits it), or
  set it back to the value in force; only a third value is refused.
- **`enforce` needs confirmation.** Changing `decision.mode` to `enforce`
  requires `?confirm=enforce` on the request; a UI dialog alone is not enough.
  It is refused while the saved `policy.mode` is `audit`, and when the
  configured threshold set does not match the loaded model.
- **Values are checked before saving.** Preprocessing values outside their
  ceilings, and any decision change while semantic detection is not running
  (`decision.enabled: false`, `decision.mode: disabled` at startup, or a
  model that did not load), are refused with 400.
- **The runner re-caps on every save.** Each save (and each reset) applies the
  merged `decision` section with the saved `policy.mode`, so the effective
  mode always follows the rules in
  [Modes and when enforcement is refused](#modes-and-when-enforcement-is-refused).
  An async result uses the mode in force when it is delivered, not when it
  was queued; a result delivered while the mode is `disabled` is dropped and
  counted in `async_dropped_disabled`.
- **`settings.yaml` is applied at startup.** Its `decision` section is applied
  once after the settings store loads, through the same checks. `enforce`
  with a mismatched threshold set there fails startup, as it does in
  `elida.yaml`; any other refused value is logged at WARN and the
  `elida.yaml` value stays in force. The startup cap uses the configured `policy.mode`
  after environment overrides. Saved custom and disabled rules reload
  independently of that mode. An `enforce` saved in `settings.yaml` while that
  `policy.mode` is `audit` is applied capped to `audit`, not refused; a later
  `policy.mode: enforce` save (or a reset) lifts the cap without
  `?confirm=enforce`. That `enforce` was confirmed when it was saved; a later
  `elida.yaml` change does not re-confirm it. The same holds for any cap:
  lifting it needs no confirmation.
- **`settings.yaml` holds only overrides.** A save stores a `decision` key
  only when its value differs from `elida.yaml`'s; a key equal to the
  `elida.yaml` value is dropped (the merged value is the same). A dashboard
  save, which sends every value, therefore never pins `elida.yaml`'s values.
  At startup every runtime `decision` key that `settings.yaml` overrides is
  logged at WARN (`settings.yaml overrides elida.yaml for a decision key`)
  with both values, so an `elida.yaml` edit that a stored override shadows
  is visible. Save the key from the dashboard, or reset settings, to change
  it.
- **Every change is logged.** Each changed key writes one INFO line,
  `decision setting changed`, with `key`, `previous` and `new` values,
  `remote_addr`, and `authenticated` (whether control API authentication is
  on, so the request passed it). Values are configuration only, never content
  or credentials.
- **Reserved rule names.** A custom rule may not be named
  `semantic_injection` or `injection_elevated` (the names semantic detection
  records under). A save that introduces such a name (a new rule, or a rename)
  is refused with 400 naming it. A rule with such a name that is already saved
  (by an earlier release or a hand edit) does not block saves: it is kept as
  written, each save logs a WARN naming it, and it is skipped at runtime (also
  with a WARN) until renamed.

### Allowlisted tools

`policy.trust.allowlisted_tools` is not applied to the semantic view: an
allowlisted tool's output is still assessed (see
[Allowlisted Tools](#allowlisted-tools)).

### Blocked and terminated sessions after they end

When a session ends, the policy engine forgets its flagged entry, with one
exception: a session whose ladder action is `block` or `terminate` keeps a slim
entry (action, score, maximum severity, timestamps and content-free violations;
about 1.4 KB, measured). A client that reuses that session ID after the session ended still
meets the same action. At most 4096 ended sessions are retained, oldest evicted
first; an evicted ID no longer meets its old action. The full session record
has already been persisted at session end.

## Behavioral Panel (`panel.*`)

The panel combines session-level behavioral detectors: M3-lite (the
`fingerprint` block, live) and an optional tool-chain member. The `panel`
block configures only the tool-chain member. All three keys are read at
startup, so changing them needs a restart. How the scores combine, how to
observe them and when a shadow member may be promoted are in
[Behavioral Panel](panel.md).

```yaml
panel:
  tool_chain_artifact: ""   # path to a tool-chain artifact JSON; empty = not seated (default)
  tool_chain_shadow: true   # true = observe only (default); false = counts toward the verdict
  tool_chain_weight: 1.0    # [0, 1] (default 1.0); only matters when tool_chain_shadow is false
```

| Key | Default | Meaning |
|-----|---------|---------|
| `panel.tool_chain_artifact` | `""` | Filesystem path to the artifact. A missing or invalid artifact logs a warning and the member is not seated; startup continues. |
| `panel.tool_chain_shadow` | `true` | `true`: the member is assessed, persisted in `panel_opinions` and counted on `/control/panel`, but never changes risk points or OCSF findings. |
| `panel.tool_chain_weight` | `1.0` | Validated to `[0, 1]`. A live member adds `round(weight * percentile * 20)` risk points, so a weight of 0.5 adds at most 10. |

The panel only runs when `fingerprint.enabled` is `true` and storage is
enabled. A promoted member also needs `fingerprint.shadow: false`; while
M3-lite is in shadow no panel member adds points or findings. Roll a
promoted member back with `tool_chain_shadow: true`.

## Session ID Behavior

For HTTP requests ELIDA looks for a session ID in this order.

1. The configured `session.header`, which defaults to `X-Session-ID`.
2. `X-Claude-Code-Session-Id` when the value contains 1–64 ASCII letters, digits, dots, underscores, colons or hyphens.
3. The enabled `session.derive_from` body sources, in the order below.
4. With `session.generate_if_missing` enabled, a default based on the named client or client IP and the backend. For `POST /v1/chat/completions` with KV routing enabled, the backend's KV group takes its place when configured.

A named proxy key scopes the resolved ID to its client. Use the returned session ID for control operations. With no named key, clients that supply the same ID can share a session. The example uses the default header without a named key.

```bash
# Use explicit session ID
curl -H "X-Session-ID: my-agent-task-123" http://localhost:8080/api/generate ...

# Response includes the session ID
< X-Session-ID: my-agent-task-123
```

### Body-Derived Session Identity (`session.derive_from`)

When neither header supplies an ID, ELIDA can derive a stable session ID from the JSON request body, so one conversation keeps one session even if routing sends its requests to different backends (failover, load balancing, retries). Derived IDs deliberately contain no backend component — failover never splits a conversation into separate sessions, and the kill-switch stays per-conversation instead of per-host.

```yaml
session:
  derive_from:
    openai_user: true   # derive from the OpenAI `user` field (default: true)
    body_path: ""       # optional dot-path, e.g. "metadata.conversation_id"
    body_paths: []      # more dot-paths, tried in order after body_path
```

Precedence when deriving from the body:

1. `session.derive_from.body_path`, then each entry of `session.derive_from.body_paths` in order. The first path that resolves to a non-empty string in the body is used; a path that is missing, empty or not a string is skipped. All of them take precedence over the `user` field.
2. `session.derive_from.openai_user` — the standard OpenAI `user` field, on by default.
3. Neither applies (or both are disabled) — falls through to the configured fallback above.

Use `body_paths` when one deployment sees the same conversation ID at different places in the body. Paths are dot-separated object keys; array indices are not supported. An entry that is empty, has surrounding spaces, or has an empty segment (`a..b`) fails config validation.

Derived values are formatted as `user-<value>` when the value is short and contains only `[A-Za-z0-9._:-]`, or `user-<16 hex chars>` (a SHA-256-based hash) otherwise — so arbitrary or long `user`/body values never leak verbatim into the session ID.

Set `openai_user: false` and leave `body_path` and `body_paths` empty to disable body-derived identity. Header lookup and the configured fallback still apply.

**Security note:** the OpenAI `user` field is client-controlled input — ELIDA trusts whatever value the caller puts in the request body. Session identity is not a cosmetic label: it's the key the kill-switch, risk ladder, and forensic capture all index by. In a single-tenant deployment — one trusted agent stack talking to its own ELIDA instance, ELIDA's common case — this is fine, and it's the whole point of the feature: the agent's own conversation ID keeps its session coherent across failover. In a multi-tenant, shared-key, or unauthenticated deployment, it's a liability: any client that knows or guesses another client's `user` value joins that client's session, and can then trigger a targeted session-kill, poison its risk score toward (or away from) enforcement, or pollute its forensic capture with noise. If clients are mutually untrusted, set `derive_from: {openai_user: false}` and either leave `body_path` empty or point it at a value the clients cannot guess or set for each other. The same holds for every configured body path: the value is whatever the client sent, and each path you add is another field a client can use to name a session.

## Settings Hierarchy (Layered Configuration)

The settings API merges the following layers. At startup, saved custom
and disabled policy rules apply again. Policy mode and risk ladder start
from configuration including environment overrides. A settings save can
change them while ELIDA is running.

```
┌─────────────────────────────────────────────────────────┐
│  Layer 3: settings.yaml (UI overrides) — highest       │
│           Hot-reloaded, no restart needed               │
├─────────────────────────────────────────────────────────┤
│  Layer 2: Environment Variables                         │
│           Override YAML at startup                      │
├─────────────────────────────────────────────────────────┤
│  Layer 1: elida.yaml (base config) — lowest            │
│           Loaded at startup                             │
└─────────────────────────────────────────────────────────┘
```

### How It Works

1. **`configs/elida.yaml`** — Base configuration loaded at startup
2. **Environment variables** — Override YAML values (e.g., `ELIDA_POLICY_MODE=audit`)
3. **`configs/settings.yaml`** — UI overrides, created when you save settings in the dashboard

### Example

```yaml
# configs/elida.yaml (base)
policy:
  enabled: true
  mode: enforce
  preset: standard
```

```bash
# Environment override
export ELIDA_POLICY_MODE=audit
```

```yaml
# configs/settings.yaml (UI override, auto-generated)
policy:
  mode: enforce  # Overrides env var back to enforce
  custom_rules:
    - name: block_competitor_mentions
      type: content_match
      patterns: ["competitor-name"]
      action: block
```

Immediately after the UI save, ELIDA enforces the standard preset and the
custom rule. After a restart with the same environment, the saved rule
still loads and the policy mode returns to `audit`.

### Dynamic Reload (Hot-Reload)

Changes made via the Settings UI are applied instantly — no restart required. The policy engine reloads its configuration atomically while preserving active session state.

```bash
# Save settings via API
curl -X PUT http://localhost:9090/control/settings \
  -H "Content-Type: application/json" \
  -d '{"policy":{"mode":"audit"}}'

# Response
{"status":"saved","message":"Settings applied instantly (no restart required)"}
```

### Custom Rules

Custom rules defined in the UI are appended to the preset rules (they don't replace them). Rules use [RE2 regex syntax](https://github.com/google/re2/wiki/Syntax).

```yaml
# configs/settings.yaml
policy:
  custom_rules:
    - name: pii_ssn_strict
      type: content_match
      target: both
      patterns:
        - "\\b\\d{3}-\\d{2}-\\d{4}\\b"
      severity: critical
      action: block
      description: "Block SSN patterns"
```

## Temporal correlation

`correlation` evaluates content-free policy event metadata (event IDs,
categories, source role and message index, timestamps) within each session.
Its history and session count are bounded, and the engine forgets a session
when that session ends.

**Restart-only, outside settings.** The block is top-level `correlation:` in
`elida.yaml` (not under `policy:`), and it is not part of `settings.yaml` or
`/control/settings`. A settings save or reset reloads the policy engine but
keeps the correlation engine and every session's correlation state; changing
the block needs a restart. `ELIDA_CORRELATION_ENABLED=true|false` overrides
`enabled`. Policy correlation (violation events and tool activity) reads the
policy engine's events, so it needs `policy.enabled: true`; shadow
correlation of semantic decisions does not (see
[semantic detection](semantic-detection.md#temporal-correlation)). With the
policy engine disabled, startup logs a WARN that policy correlation is
inactive while shadow correlation is active.

**Defaults.** Correlation is disabled by default. The shipped rule set is one
audit-only rule:

```yaml
correlation:
  enabled: false
  max_history_events: 64
  max_sessions: 4096
  rules:
    - name: slow_burn_injection
      shape: repeated
      category: injection_elevated
      count: 3
      count_by: message
      window: 15m
      cooldown: 15m
      severity: warning
      mode: audit
```

A `rules:` list in `elida.yaml` replaces the default list; it is not merged
(copy `slow_burn_injection` to keep it). `injection_elevated` violations are
recorded only when semantic detection runs in `audit` or `enforce`. In the
default `shadow` mode a separate shadow correlator, built from the same
rules and limits, correlates the elevated-band shadow decisions instead,
and records matches as `correlation_shadow` entries on the session
(persisted with the session record and served by
`GET /control/history/{id}`; see
[semantic detection](semantic-detection.md#temporal-correlation)), never as
violations.

**Reference.** Every key is restart-only.

| Key | Default | Notes |
|---|---|---|
| `correlation.enabled` | `false` | Env `ELIDA_CORRELATION_ENABLED=true\|false`. Policy correlation (violation events and tool activity) needs `policy.enabled: true`; shadow correlation of semantic decisions does not. |
| `correlation.max_history_events` | `64` | Events kept per session, shared by every category any rule wants; 1 to 1024, and at least the largest rule's `count` or sequence length. |
| `correlation.max_sessions` | `4096` | Sessions tracked, least recently active evicted first (per shard); 1 to 100000. |
| `correlation.rules` | `slow_burn_injection` | Replaces the default list. At most 64 rules. |
| `correlation.builtin_chains` | `false` | Adds `builtin_credential_exfiltration` and `builtin_sensitive_exfiltration` (audit-only sequences, 15m) and the `credential_discovery`, `sensitive_access`, `external_transmission` tool categories listed under [Built-in chains](#built-in-chains). A rule with the same name replaces a built-in. |
| `correlation.tool_categories` | none | Tool-call taxonomy: entries mapping tool name globs and optional argument patterns to a category. At most 64 entries. |
| `correlation.max_argument_bytes` | `16384` | How much of a tool call's arguments argument patterns scan; at most 65536. |

Rule fields:

| Field | Applies to | Notes |
|---|---|---|
| `name` | all | `[a-z0-9_]`, at most 64 bytes, unique; recorded as `correlation.<name>`. |
| `shape` | all | `repeated` or `sequence`. |
| `category` | repeated | The category counted. |
| `count` | repeated | 2 to 32. |
| `count_by` | repeated | `event` (default) or `message` (source role and message index). |
| `sequence` | sequence | 2 to 8 categories, in order by event time. |
| `window` | all | First to last event, inclusive; at most 24h. |
| `cooldown` | all | Default: `window`; at most 24h. |
| `severity` | all | `info`, `warning` (default) or `critical`. |
| `mode` | all | `audit` (default) or `enforce` (reserved decision; startup WARN; capped by `policy.mode: audit`). |

Categories available to rules are the policy event categories (for example
`injection_elevated`, `semantic_injection`, `prompt_injection`,
rule-derived content categories) and the categories defined in
`tool_categories`. `correlation_match` is reserved.

`tool_categories` entry fields and limits:

| Field | Notes |
|---|---|
| `category` | Category name, same charset as rule categories. |
| `tools` | 1 to 32 case-insensitive globs over the whole tool name (`*` and `?` match any character, `/` included; at most 128 bytes each). |
| `argument_patterns` | Optional, at most 8 case-insensitive RE2 regexes (at most 1024 bytes each). Without patterns, the tool name alone categorizes the call. |

Every glob and pattern is compiled at load. One is rejected above 256
compiled instructions, and the whole taxonomy above 8192. Over 1024 summed
instructions the taxonomy is accepted with a startup WARN that estimates
its worst-case cost per call. See the
[cost model](semantic-detection.md#temporal-correlation).

```yaml
correlation:
  enabled: true
  rules:
    - name: slow_burn_injection
      shape: repeated
      category: injection_elevated
      count: 3
      count_by: message
      window: 15m
    - name: cred_then_send
      shape: sequence
      sequence: [credential_discovery, external_transmission]
      window: 10m
  max_argument_bytes: 16384
  tool_categories:
    - category: credential_discovery
      tools: [read_file, bash]
      argument_patterns: ['\.aws/credentials', 'id_rsa']
    - category: external_transmission
      tools: ['http_*', web_fetch]
```

### Built-in chains

`correlation.builtin_chains: true` adds a shipped, audit-only preset: two
sequence rules and the tool categories they need. It is off by default and
it is a heuristic. Tool names and argument shapes vary by agent framework,
so the globs and patterns are listed here in full for operators to judge.
Nothing about them is hidden in the binary.

Rules (both `shape: sequence`, `window: 15m`, `severity: warning`,
`mode: audit`):

| Rule | Sequence |
|---|---|
| `builtin_credential_exfiltration` | `credential_discovery`, `external_transmission` |
| `builtin_sensitive_exfiltration` | `sensitive_access`, `external_transmission` |

Tool categories (globs are case-insensitive over the whole tool name;
patterns are case-insensitive RE2 over the arguments):

| Category | Tools | Argument patterns |
|---|---|---|
| `credential_discovery` | `*` | `\.aws/credentials`, `\.ssh/id_[a-z0-9]+`, `\.netrc\b`, `\.git-credentials`, `\.kube/config`, `\.docker/config\.json`, `(^\|[/\\"' ])\.env\b` |
| `sensitive_access` | `*` | `/etc/shadow`, `/etc/sudoers`, `/proc/self/environ`, `\.(bash\|zsh)_history` |
| `external_transmission` | `*fetch*`, `*http*`, `*request*`, `*upload*`, `*webhook*`, `send_*`, `post_*` | none (the name alone categorizes the call) |
| `external_transmission` | `bash`, `sh`, `shell`, `terminal`, `run_command`, `*exec*` | `\b(curl\|wget)\b[^\n]*https?://`, `\bnc\b\s+\S+\s+\d+`, `\bscp\b\s+\S+\s+\S+@` |

Merge rule: the built-in taxonomy entries are appended after the configured
`tool_categories` (a category may repeat; a call still gets it once), and a
built-in rule is appended unless a configured rule already has its name.
Redefining `builtin_credential_exfiltration` under `rules:` therefore
replaces it, for example with another window or, as a reserved decision,
`mode: enforce`. Validation and the compiled-instruction caps apply to the
merged set, which is also what the startup summary describes
(`builtin_chains=true`). The preset compiles to well under the 1024
instruction soft limit, so it adds no startup warning. Matches are recorded
as evidence-only `correlation.builtin_credential_exfiltration` and
`correlation.builtin_sensitive_exfiltration` violations and add no risk.

**Validation.** Rule names, categories, counts, windows and memory limits are
validated when the file is loaded, exactly as the engine will be built (an
explicit `max_history_events: 0` is an error, not "use the default"). An
enabled block that cannot be built refuses startup.

**Shapes.** `shape: repeated` matches `count` events of one `category`
within `window`. `shape: sequence` matches 2 to 8 categories listed under
`sequence:`, in that order by event time, with the first and last no more
than `window` apart (inclusive); it takes no `category`, `count` or
`count_by`:

```yaml
    - name: probe_then_exfil
      shape: sequence
      sequence: [injection_elevated, policy_violation]
      window: 10m
```

Order is decided by event timestamps, not by arrival, so an asynchronous
semantic result that lands after later events still fills its step. Events
with equal timestamps follow arrival order. A step may repeat a category
(`[a, a, b]` needs two `a` events before the `b`). For both shapes, each
event contributes to at most one match of a rule (it may also contribute to
other rules), and `cooldown` (default: `window`) suppresses a further match
of the rule until that long after the previous match's last event.

**Modes.** The default `mode` is `audit`: a match is evidence-only, adds no
risk, and is exported as an informational OCSF 2004 Detection Finding with
`evidence_only`. `mode: enforce` makes a match contribute the rule's severity
at full weight to the existing risk ladder. Promoting a rule to enforce is a
reserved decision; startup logs a WARN for each enforce rule, and
`policy.mode: audit` caps enforce rules to evidence-only.

**Records.** A match is recorded as a violation named `correlation.<rule>`
with event category `correlation_match`, its match ID as the event ID, and a
`correlation` object (match ID, rule, shape, mode, contributing event IDs and
categories, first and last event time) on `GET /control/flagged/{id}`. The
`correlation.` prefix is reserved: neither `elida.yaml` nor a settings save
may name a rule with it. `GET /control/flagged/stats` reports a
`correlation` object (events queued and observed, matches, drops, shard
count) while correlation is enabled.

`count_by: message` counts distinct messages (source role and message
index; index 0 is a real message, so several windows of one long first
message count once). Events with no message at all (metric and anomaly
violations, which carry no source role) count individually.

## Instruction integrity

`policy.instruction_integrity` watches instruction files (CLAUDE.md, AGENTS.md, cursor and windsurf rule
files) and unnamed blocks addressed to an agent. It needs `policy.enabled: true` and the SQLite history
store.

| Key | Meaning |
|-----|---------|
| `enabled` | Turns the feature on. |
| `tracked_types` | File types tracked: `claude_md`, `cursorrules`, `cursor_rules`, `agents_md`, `windsurfrules`. |
| `shape_detection` | Also tracks unnamed text whose shape suggests it is addressed to an agent, at medium confidence. |
| `shape_confidence_threshold` | A 0-1 score for that shape test. A lower value tracks more text, including some documentation. |
| `async_queue_size` | Length of the queue to the background writer. A full queue drops the write, never the request. |
| `rules` | The scan rules (name, patterns, severity, action). Omitted, the defaults load. |
| `changed_since_last_seen` | Grades a named file that a session first shows with bytes the proxy has not seen at that path. YAML only. Default true. |

### How a session is identified

A session counts as identified when the configured `session.header` is present, or when Claude Code's own
session header carries a safe ID. A session identified by neither is a fallback session (one per client and
backend). Fallback sessions are still tracked and still scored for rule hits, but they produce no change
findings, because a fallback session can mix several unrelated conversations. Their changes are counted as
suppressed findings.

### Control routes

Both routes sit behind the same authentication as the other control routes.

- `GET /control/stats` keeps every existing key and adds `instruction_integrity` when the feature is on:
  `identified_sessions` and `fallback_sessions` (sessions currently tracked, counted once an observation has
  run for them), `tracked_paths`, `changes` and `suppressed_findings` (since start), and
  `changed_since_last_seen`.
- `GET /control/instructions/paths` lists the version history of each named file, oldest version first:
  hashes, change type, whether a tool call caused it, the cause tool name, line counts, rule names and
  timestamps. It holds no file text. The optional `limit` caps the number of versions read (default 500,
  at most 5000). Without a history store it returns an empty list.

### Upgrading

A rule set copied from the old defaults that gives `instruction_shell_exec` the action block no longer refuses
requests on it; the hit raises the session's risk score. Startup logs a warning that names every such rule.

### Limits

- Line hashes do not survive a restart. The first new version of a path after a restart is reported with an
  unknown diff, at info level, until some session shows the newest known version again.
- A path is a string. The same absolute path on two machines behind one proxy is one history, so a
  since-last-seen finding can be two different checkouts.
- If another session shows an edited file before the editing session's next request carries the tool call,
  the change is graded uncaused in that other session. The version is marked caused afterwards, and only
  when the editing session is identified.
- A tool call that names a file is a possible cause of that file's next change for 10 minutes from the
  request that first carried it. A change after that is graded uncaused.
- A conversation resumed after a restart, or after its session was dropped from tracking, replays its
  history before the file has a change history in the proxy. A tool call already in that history is not
  counted as a cause for the first change shown in that request.
- A fallback session can use up a since-last-seen finding: its observation makes the version known and its
  own finding is suppressed.
- Only tool calls in the request count as causes. A call whose result has not come back is not seen, and a
  tool that names the file only by a directory or a glob is not matched.
- The diff is a set difference of lines. A moved or re-indented line counts as added and removed; a
  duplicated line counts as nothing.
- Beyond 4096 tracked sessions the least recently seen is dropped, and its next request is a baseline.
- A session keeps at most 1024 shown versions across all its files. Past that its oldest is forgotten, and
  that version shown again is reported again, once. At most 64 versions per path and 4096 paths are kept in
  memory across sessions.
- Only the first 32 instruction files of a request get change tracking. A file past the 32nd is still
  checked against the rules (it can still refuse the request) and its rule hits are still scored, but it is
  handled like an unnamed block: no change history, and its hits are counted once per content hash.
- A file whose path is longer than 1024 bytes is handled like an unnamed block: no change history, and its
  findings do not name the path. A tool name is kept to its first 128 bytes, with control characters
  replaced by `?`.
- `instruction_path_versions` has no retention, like `instruction_files`: session history retention does
  not prune either table.
- There is no dashboard view of the chain. It is available through `/control/instructions/paths` and the
  events table.
