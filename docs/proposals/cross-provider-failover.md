# Proposal: failover that keeps an agent's session alive across providers

**Status:** design agreed 2026-12-06, not implemented. Builds on
`fix/failover-retry-path`, which makes streaming requests fail over and
limits failover to backends that speak the client's API.

## Why

When a provider fails in the middle of a coding-agent session (an outage, a
429 storm, a regional incident), the agent stops and the developer loses the
session. Gateways that translate between provider formats already exist; what
none of them focus on is the agent's *session*: keeping the conversation and
tool history intact across the switch, keeping ELIDA's record of it as one
session, and only switching to providers the operator has approved for that
traffic.

The pitch: **Claude Code keeps working through an Anthropic outage, against a
provider you approved, and the dashboard shows one session that failed over
at turn 14.**

## Where things stand today

- After `fix/failover-retry-path`, streaming and non-streaming requests both
  fail over when the backend fails before the first byte reaches the client,
  but only to a backend of the same API format; the rest are skipped. There is
  no translation between formats.
- The rehydrators (`internal/proxy/rehydrate.go`) only re-label the client's
  body for the target model; `state.Messages` is always empty in production,
  so they never rebuild a conversation.
- Failover is not sticky. Every request is routed afresh (`router.Select`),
  so after a failover the next request in the session goes back to the
  failed primary, fails again, and fails over again. `sess.Backend` records
  the last backend used but nothing routes on it.
- The fallback's reply is relayed as-is (buffered for non-streaming
  requests, streamed for streaming ones).

## Goals

1. **Anthropic Messages ↔ OpenAI Chat Completions translation**, both
   directions, for requests, non-streaming responses, streaming responses,
   and errors. This pair covers Claude Code ↔ OpenAI-compatible backends
   (LM Studio, OpenCode Zen, Ollama's `/v1`, Groq, Mistral, vLLM) and
   OpenCode ↔ Anthropic.
2. **Approved-provider policy.** Cross-format failover only goes to backends
   the operator marked as acceptable for it. Nothing changes for a config
   that doesn't opt in.
3. **One session, visible switch.** The session keeps its ID, transcript,
   tool history, flags and risk across the switch. The dashboard shows which
   backend served each turn and when the switch happened.

## Non-goals

- Ollama's native `/api/chat` format, the OpenAI Responses API, Gemini's
  native API. Each is another format pair; add later if wanted.
- Failing over a stream that already started sending to the client. Once
  bytes have gone out, the turn fails as it does today.
- Matching model quality. A local model picking up a Claude session will be
  worse; the goal is that the session continues, not that it is as good.
- Load balancing or cost routing across providers.

## Anti-goals (would make this a failure even if it works)

- A client's provider credential ever reaching another provider. A
  cross-format fallback must have its own `api_key`; without one it is
  skipped.
- Silent failover. The client may not notice, but the operator must: logs,
  session record, dashboard.
- Breaking same-format behaviour or adding latency to requests that never
  fail.

## Design sketch

### Config

```yaml
failover:
  enabled: true
  fallback_order: [anthropic, zen, lmstudio]
  cross_format:
    enabled: false          # opt-in; off keeps today's same-format-only rule
    allow: [zen]            # backends that may receive translated traffic

backends:
  zen:
    url: "https://opencode.ai/inference/openai"
    type: openai
    api_key: "${ZEN_API_KEY}"   # required for cross-format; never the client's key
    model: "big-pickle"         # model to use when taking over a session
```

### Decisions

- **Approval: a per-backend allow list.** `failover.cross_format.allow`
  names the backends that may receive translated traffic, and each must
  have its own `api_key`. No policy-based gating in this version.
- **Stickiness: stay on the fallback.** Once a session has failed over, its
  later requests go straight to the fallback until the session ends, for
  same-format and cross-format failover alike. Ordinary (non-retry) requests
  on a cross-format fallback are therefore translated too, not only the
  failover retry.
- **Thinking blocks: drop and log.** They are stripped from translated
  requests; the count is logged and recorded on the session. The model is not
  told.

### Request flow

1. Primary fails before any byte reaches the client (connect error, 5xx,
   429 without Retry-After).
2. Pick the next fallback in `fallback_order`. Same format: retry as today.
   Different format: only if `cross_format.enabled`, the backend is in
   `allow`, and it has its own `api_key`; else skip.
3. Translate the client's request into the fallback's format and send it to
   the fallback's endpoint for that format (`/v1/chat/completions` or
   `/v1/messages` under its base path).
4. Translate the response back into the client's format, streaming event by
   event, and relay it.
5. Record the switch on the session and pin the session to the fallback.
6. Later requests in the session skip routing and go to the pinned backend,
   translated in both directions when its format differs from the client's.

### Translation (Anthropic ↔ OpenAI Chat Completions)

Package `internal/translate`, pure functions with no proxy dependencies:
request, response, stream (a stateful event converter), and error.

| Anthropic | OpenAI Chat Completions | Notes |
|---|---|---|
| top-level `system` (string or blocks) | leading `system` message | |
| `messages[].content` text blocks | `content` string / parts | |
| `tool_use` block | assistant `tool_calls[]` | `input` object ↔ `arguments` JSON string |
| `tool_result` block (user turn) | `role: tool` message with `tool_call_id` | one user turn may become several tool messages |
| `tools[].input_schema` | `tools[].function.parameters` | |
| `tool_choice` | `tool_choice` | `any` ↔ `required` |
| `max_tokens` (required) | `max_tokens` / `max_completion_tokens` | default when going to Anthropic |
| `stop_sequences`, `temperature`, `top_p` | same | |
| `stop_reason` | `finish_reason` | `end_turn`↔`stop`, `tool_use`↔`tool_calls`, `max_tokens`↔`length` |
| `usage.input/output_tokens` | `usage.prompt/completion_tokens` | |
| image blocks (base64) | `image_url` data URL | |

**Dropped, with a log line:** `thinking` / `redacted_thinking` blocks (their
signatures can't be produced or verified by another provider), `cache_control`,
`anthropic-beta` headers, server-side tools (web search, code execution),
`metadata`, citations.

**Streaming (OpenAI → Anthropic, the Claude Code case):** synthesize
`message_start`; open a `text` content block on the first content delta;
open a `tool_use` block per new `tool_calls[i]` index and turn its argument
fragments into `input_json_delta`; close blocks on index change or finish;
emit `message_delta` with the mapped stop reason and usage; `message_stop`.
The reverse direction maps `content_block_delta` text and
`input_json_delta` into `chat.completion.chunk` deltas.

### Session record

- The session already records `backends_used`. Add per-turn backend on the
  conversation turns, plus a `failover` event (time, from, to, reason, format
  translated or not) that the dashboard's session detail shows.
- Policy, redaction and capture run on the client-facing request and on the
  translated response, so the transcript reads in one format.

## Testing

- `internal/translate`: table tests per mapping row, and round-trip tests
  (Anthropic → OpenAI → Anthropic preserves text, tool calls and results).
- Golden streams: real recorded Claude Code and OpenCode SSE, translated and
  checked event by event.
- End-to-end in `test/integration`: Claude Code-shaped streaming session,
  primary returns 529 mid-session, fallback is a fake OpenAI server; assert
  the client receives a valid Anthropic stream with a tool call, the session
  stays one session, and the fallback never sees the client's key.
- Live: `scripts/live-suite.sh` run with Claude Code against an Anthropic
  primary that is made to fail, LM Studio as the approved fallback.

## Delivery

1. `fix`: sticky failover, same format only: a session that failed over
   stays on its fallback.
2. `feat`: `internal/translate` package with tests, not wired in.
3. `feat`: cross-format failover behind `failover.cross_format`, plus session
   record and dashboard.

## Open questions

None outstanding; see Decisions.
