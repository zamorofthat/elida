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
- Failover is sticky (delivery step 1, done): a session that failed over is
  pinned to its fallback, the pin moves if the pinned backend fails, and
  `POST /control/sessions/{id}/unpin` removes it. Which backends failed is
  tracked per request, so a blip no longer excludes a backend for the rest
  of the session.
- Failure detection and fit (delivery step 2, done): a 429 whose
  `Retry-After` is longer than `failover.max_retry_after` is a failure; a
  streaming request with no response headers within
  `failover.first_byte_timeout` is a failure; a fallback whose
  `context_window` is smaller than the request is passed over; and when no
  backend can serve a request the client gets an error in its own format
  (Anthropic `overloaded_error` with 529, otherwise a 503). Both limits are
  off unless set. Three things differ from the sketch below: the first-byte
  limit applies to streaming requests only (a non-streaming reply sends its
  headers when the whole answer is ready); a rate limit that no fallback
  can take is relayed as the provider's own 429 with its `Retry-After`; and
  a request is sized from its length, scaled by the tokens per byte the
  provider last counted for the session, because an agent's session mixes
  large and small requests and the last reply alone can be a small one.
- Nothing in production marks a backend unhealthy, so each session
  discovers an outage for itself.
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
3. **Only fail over to a backend that fits.** A fallback whose context
   window is smaller than the session is skipped, like one that speaks
   another API.
4. **Catch the failures that matter.** Hung backends and long rate-limit
   waits fail over, not only connection errors and 5xx.
5. **One session, visible switch.** The session keeps its ID, transcript,
   tool history, flags and risk across the switch. The dashboard shows which
   backend served each turn and when the switch happened.

## Non-goals

- Ollama's native `/api/chat` format, the OpenAI Responses API, Gemini's
  native API. Each is another format pair; add later if wanted.
- Active health checks (pinging backends, as an SBC does with OPTIONS) and
  sharing one session's discovery of an outage with others. Each session
  still finds out for itself; worth a follow-up.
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
  first_byte_timeout: 30s   # no response headers by then = failed (0 = off)
  max_retry_after: 10s      # a 429 asking to wait longer than this = failed
  cross_format:
    enabled: false          # opt-in; off keeps today's same-format-only rule
    allow: [zen]            # backends that may receive translated traffic

backends:
  zen:
    url: "https://opencode.ai/inference/openai"
    type: openai
    api_key: "${ZEN_API_KEY}"   # required for cross-format; never the client's key
    model: "big-pickle"         # model to use when taking over a session
    context_window: 128000      # tokens; unset = unknown, treated as large enough
```

`context_window` is the source of truth for how much a backend can take.
(An A2A agent card has no standard field for it, and the plain
OpenAI-compatible `/v1/models` list does not report it. LM Studio's and
Ollama's native APIs do, so auto-detection for those can follow later.)

### Decisions

- **Approval: a per-backend allow list.** `failover.cross_format.allow`
  names the backends that may receive translated traffic, and each must
  have its own `api_key`. No policy-based gating in this version.
- **Stickiness: stay on the fallback.** Once a session has failed over, its
  later requests go straight to the fallback until the session ends, for
  same-format and cross-format failover alike. Ordinary (non-retry) requests
  on a cross-format fallback are therefore translated too, not only the
  failover retry.
- **Failure memory is per request, the pin is per session.** Which backends
  were already tried is tracked for the request being retried, not kept on
  the session forever. The session keeps one thing: the backend it is pinned
  to. If the pinned backend later fails, failover runs again from there and
  the pin moves.
- **An operator can unpin.** `POST /control/sessions/{id}/unpin` sends the
  session's next request back through normal routing.
- **Thinking blocks: drop and log.** They are stripped from translated
  requests; the count is logged and recorded on the session. The model is not
  told.

### Request flow

1. Route the request and find its session as today (sessions are keyed by
   client and routed backend, so routing comes first). If the session is
   pinned, the pinned backend replaces the routed one.
2. The backend fails before any byte reaches the client: a connection
   error, a 5xx, no response headers within `first_byte_timeout`, or a 429
   with no `Retry-After` or one longer than `max_retry_after`.
3. Pick the next fallback in `fallback_order` that can serve the request.
   A backend is passed over, without being contacted or counted as an
   attempt, when:
   - it has no model compatible with the one requested;
   - its `context_window` is smaller than the session's size, taken from
     the input-token count of the session's last reply (or estimated from
     the request body when there is none yet);
   - it speaks another API and `cross_format` is off, or it is not in
     `allow`, or it has no `api_key` of its own.
4. Same format: re-address the client's request to the fallback. Other
   format: translate the request and send it to the fallback's endpoint for
   that format (`/v1/chat/completions` or `/v1/messages` under its base
   path), with headers built from scratch (see Credentials).
5. Relay the reply, translated back into the client's format event by event
   when the formats differ.
6. Record the switch on the session and pin the session to the fallback.
7. If no fallback can serve the request, answer in the client's own error
   format: for an Anthropic client an `overloaded_error` with status 529,
   for an OpenAI client a 503 error object, so the agent's own retry logic
   applies.

### Credentials

A same-format retry starts from the client's headers, as normal forwarding
does. A translated request does not copy the client's headers at all: it
carries only `Content-Type`, `Accept`, the fallback's own credential
(`x-api-key` plus `anthropic-version` for Anthropic, `Authorization: Bearer`
otherwise) and `User-Agent: elida` (ELIDA adds no tracing headers to
backend requests today). The client's `Authorization`,
`x-api-key`, `anthropic-beta` and provider-specific headers never cross.

### Other endpoints on a pinned cross-format session

Only the chat call is translated. For an Anthropic client pinned to an
OpenAI-format backend, `POST /v1/messages/count_tokens` is answered by
ELIDA with an estimate (the same estimate used for the context check);
everything else returns a 404 in the client's error format. Model-list and
HEAD probes are already forwarded without a session and are unaffected.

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

**Rules beyond the table:**

- *Turn structure.* Anthropic requires alternating user/assistant turns and
  a `tool_result` directly after its `tool_use`: consecutive OpenAI messages
  of one role are merged, and `role: tool` messages are folded into one user
  turn. System messages after the first are appended to `system`.
- *Tool-call IDs* pass through unchanged where the target accepts them
  (Mistral requires nine alphanumeric characters; Anthropic letters, digits,
  `_` and `-`). One the target would reject is replaced by an ID derived
  from it by hashing, the same way every time, so results still match their
  calls and no per-session table is needed.
- *Tool errors.* `is_error: true` becomes a tool message whose content is
  prefixed `Error: `; nothing maps back.
- *Usage.* Requests to OpenAI-format backends set
  `stream_options.include_usage` so token accounting survives the switch.
- *Model name.* Replies carry the model the client asked for, not the
  fallback's; the real one is on the session record. A fallback has one
  `model`, so every model the client uses maps to it.
- *Limits.* `max_tokens` is capped to what the fallback accepts; the
  `thinking` request option is removed along with thinking blocks.

- *System messages inside the conversation.* Claude Code sends
  `role: system` messages partway through a conversation, some carrying
  `tool_addition` blocks that add tools. Their text joins the leading
  system message (not every OpenAI-compatible server accepts a system
  message mid-conversation) and the added tools join `tools`.
- *A stream that stops early.* If the backend's stream ends with
  neither a finish reason nor `[DONE]`, an Anthropic client gets an `error` event and an OpenAI
  client gets no `finish_reason` and no `[DONE]`. Half a reply is never
  closed as a whole one.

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
  checked event by event (`internal/translate/testdata`).
- Your own traffic: `ELIDA_TRANSLATE_CAPTURES=captures.jsonl go test
  ./internal/translate -run TestCapturedTraffic` translates every captured
  request and reply stream and checks the results are well formed and carry
  the same text and tool calls.
- End-to-end in `test/integration`: Claude Code-shaped streaming session,
  primary returns 529 mid-session, fallback is a fake OpenAI server; assert
  the client receives a valid Anthropic stream with a tool call, the session
  stays one session, and the fallback never sees the client's key.
- Selection: a request larger than a fallback's `context_window` skips it;
  a hung backend fails over after `first_byte_timeout`; a 429 with a long
  `Retry-After` fails over and one with a short wait does not; skipped
  backends never use the retry budget; a blip on a backend does not exclude
  it from later requests.
- Credentials: in both directions, no client credential or
  provider-specific header reaches a backend of another format.
- Live: `scripts/live-suite.sh` run with Claude Code against an Anthropic
  primary that is made to fail, LM Studio as the approved fallback.

## Delivery

Each step ships on its own and leaves failover working.

1. Done. `fix`: sticky failover, same format only. The session is pinned to its
   fallback; failure memory becomes per request; the unpin control call.
2. Done. `fix`: failure detection and fit. `first_byte_timeout`,
   `max_retry_after`, `context_window`, and `failover_exhausted` in the
   client's error format.
3. Done. `feat`: `internal/translate` (requests, replies, streams, errors) with
   table, round-trip and golden-stream tests, not wired in.
4. Built, not yet merged. `feat`: cross-format failover behind `failover.cross_format`: the allow
   list, from-scratch headers, pinned-session translation, `count_tokens`,
   the session record and the dashboard. The README's cross-provider claim
   returns here.
   As built: the native `ollama` API is not translated (an `openai`-type
   backend pointed at Ollama's `/v1` is); the reply-length cap comes from a
   new per-backend `max_output_tokens`, falling back to `context_window`;
   and the failover record (`failover_events`, `translation_dropped`) is
   kept on the live session and in the control API, and saved with the
   session to SQLite history when it ends.
   Also as built: a fallback of another API that refuses a translated
   request with 401, 403 or 404, or answers with something that is not a
   reply, counts as failed, whether the session is moving to it or already
   pinned there; and `max_tokens_field` sends the reply limit as
   `max_completion_tokens` for models that only accept that name.

Steps 2, 3 and 4 are built and reviewed but not yet merged; step 4 needs
2 and 3 first.

## Open questions

None of design; see Decisions. Left to check or decide after delivery:

- **Run against one real model only.** Besides the fake fallbacks, the
  real Claude Code CLI completed a tool-call task through ELIDA against a
  real local model (`google/gemma-4-e4b` in LM Studio). No hosted
  OpenAI-compatible provider has answered a request yet. One attempt
  against Mistral (`type: mistral`, `mistral-small-latest`) failed over
  and reached Mistral's API, but the account had no plan, and Mistral
  refused it with a 400 ("You need a subscription to access this API")
  before reading the request. ELIDA returned that refusal to the client
  as an Anthropic error, as designed.
- **Which providers reject `max_tokens`.** `max_tokens_field` exists for
  them, but no provider was called to confirm which need it.
- **A fallback that stalls after its stream headers.** ELIDA waits for the
  first event to judge whether the stream is a reply. With
  `first_byte_timeout` set, that limit covers this wait too, and a stalled
  fallback is left for the next one. With it unset (the default) the wait
  has no limit, as before this work.
