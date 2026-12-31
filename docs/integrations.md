# Integrations

ELIDA complements your existing AI infrastructure. It doesn't replace your gateway, or SIEM orchestrator — it adds the session governance layer between them.

---

## LiteLLM

LiteLLM provides a unified API across 100+ LLM providers. ELIDA sits in front of LiteLLM to add session tracking and policy enforcement.

```
AI Agent → ELIDA (session/policy) → LiteLLM (provider routing) → OpenAI / Anthropic / etc.
```

### Setup

```yaml
# elida.yaml
backend: "http://localhost:4000"  # LiteLLM proxy
```

```bash
# Start LiteLLM
litellm --model gpt-4 --port 4000

# Start ELIDA in front of it
docker run -p 8080:8080 -p 9090:9090 \
  -e ELIDA_BACKEND=http://host.docker.internal:4000 \
  zamorofthat/elida:latest

# Point your agent at ELIDA
OPENAI_BASE_URL=http://localhost:8080 your-agent
```

### What each does

| Capability | LiteLLM | ELIDA |
|-----------|---------|-------|
| Multi-provider routing | Yes | Yes |
| Request-level load balancing | Yes | No |
| Session tracking | No | Yes |
| Kill switch | No | Yes |
| Policy enforcement | No | Yes |
| Risk scoring | No | Yes |
| CDR audit trail | No | Yes |

---

## Portkey

Portkey is an AI gateway with logging, caching, and request-level controls. ELIDA adds session-level governance on top.

```
AI Agent → ELIDA (session/policy) → Portkey (gateway) → Providers
```

### Setup

```yaml
# elida.yaml
backend: "https://api.portkey.ai"
```

```bash
# Point ELIDA at Portkey
docker run -p 8080:8080 -p 9090:9090 \
  -e ELIDA_BACKEND=https://api.portkey.ai \
  zamorofthat/elida:latest

# Agent talks to ELIDA, which proxies through Portkey
OPENAI_BASE_URL=http://localhost:8080 your-agent
```

### What each does

| Capability | Portkey | ELIDA |
|-----------|---------|-------|
| Request logging | Yes | Yes (session-scoped) |
| Caching | Yes | No |
| Prompt management | Yes | No |
| Session tracking | No | Yes |
| Kill switch | No | Yes |
| Real-time intervention | No | Yes |
| Risk ladder | No | Yes |
| Wire-level inspection | No | Yes |

---

## Tailscale Aperture

Aperture provides identity-aware access control via Tailscale. ELIDA adds behavioral enforcement on top of identity.

```
AI Agent → Tailscale → Aperture (identity/authz) → ELIDA (session/policy) → Provider
```

### Setup

```yaml
# elida.yaml — use Tailscale identity as session key
session:
  header: "X-Tailscale-User"
  generate_if_missing: false
```

Configure Aperture to forward traffic to ELIDA, which then proxies to the AI provider. Every ELIDA session is now tied to a Tailscale identity.

### What each does

| Capability | Aperture | ELIDA |
|-----------|----------|-------|
| Network identity | Yes (Tailscale) | No |
| ACLs (who can connect) | Yes | No |
| Session tracking | No | Yes |
| What the agent is doing | No | Yes (wire inspection) |
| Kill switch | No | Yes |
| CDR with identity | No | Yes (via identity headers) |

### Combined value

Neither tool alone provides both identity and behavioral enforcement:

- Aperture knows **who** the agent is, not **what** it's doing
- ELIDA knows **what** the agent is doing, not **who** it is
- Together: "agent `deploy-bot@prod-machine` sent `rm -rf /` — session killed, CDR with full identity attached"

---

## Oso

Oso provides agent authorization and monitoring via Tailscale. ELIDA provides wire-level session governance without requiring agent cooperation.

```
                  ┌─── Oso (agent self-reports via tailnet)
AI Agent ─────────┤
                  └─── ELIDA (inspects wire traffic) ──→ Provider
```

### Key difference

| Aspect | Oso | ELIDA |
|--------|-----|-------|
| Trust model | Agent self-reports | Zero-trust wire inspection |
| Infrastructure | Requires Tailscale tailnet | HTTP proxy (no dependencies) |
| Visibility | What agent says it did | What agent actually did |
| Intervention | Post-hoc alerts | Real-time kill/block/throttle |
| Setup | SDK + tailnet | `ANTHROPIC_BASE_URL=http://elida` |

ELIDA doesn't require agent cooperation. It sits on the wire — the agent can't lie, omit, or refuse to report. If it makes an API call, ELIDA sees it.

---

## OpenTelemetry / SIEM

ELIDA exports structured telemetry via OTLP to any compatible collector or SIEM.

```
ELIDA → OTEL Collector → Cribl / Datadog / Elastic / Grafana / Splunk
```

### Setup

```yaml
# elida.yaml
telemetry:
  enabled: true
  exporter: "otlp"
  endpoint: "your-collector:4317"
  capture_content: "flagged"  # "none", "flagged", or "all"
```

### Capture modes

| Mode | What gets sent | Use case |
|------|---------------|----------|
| `"none"` | Metadata only (no bodies) | Privacy-first, default |
| `"flagged"` | Only flagged session content | Security monitoring |
| `"all"` | Every request/response body | Full compliance audit |

### Violation fields for SIEM correlation

Every violation includes structured fields for automated SIEM rules:

```json
{
  "rule": "prompt_injection_ignore_request",
  "severity": "critical",
  "effective_severity": "warning",
  "source_role": "assistant",
  "message_index": 63,
  "event_category": "prompt_injection",
  "framework_ref": "OWASP-LLM01"
}
```

---

## A2A Agents

ELIDA proxies the A2A HTTP+JSON and JSON-RPC bindings as ordinary HTTP, including `message:stream` over SSE. To keep one A2A conversation in one session, derive the session ID from the conversation's `contextId`, which sits at a different place in each binding:

```yaml
session:
  derive_from:
    openai_user: false
    body_paths:
      - "message.contextId"          # HTTP+JSON: POST /message:send, /message:stream
      - "params.message.contextId"   # JSON-RPC: SendMessage, SendStreamingMessage
```

### Limits

- The first turn of a conversation has no `contextId` (the A2A server assigns one in its response), so that one request is recorded under the client-IP fallback session.
- The gRPC binding is not grouped this way.
- ELIDA does not parse A2A messages. Policy rules scan the request and response text as they do for any backend.
- `contextId` is sent by the client. See the security note under [Body-Derived Session Identity](configuration.md#body-derived-session-identity-sessionderive_from).

### Inspect a public Agent Card (experimental)

Choose an interface URL from a trusted operator inventory. For example, to inspect an agent that serves JSON-RPC at `/a2a`, run

```sh
elida a2a discover JSONRPC https://agent.example/a2a
```

The command requests `https://agent.example/.well-known/agent-card.json` once, directly over HTTPS. It requires exactly one matching [A2A 1.0 interface](https://a2a-protocol.org/latest/specification/) for the supplied URL and binding (`JSONRPC` or `HTTP+JSON`). Use the exact URL, including any trailing slash. The URL must have a plain path without dot segments, percent escapes, credentials, query or fragment. Use this command only with destinations you administer or have approved.

The JSON result lists the binding, protocol version, skill IDs, and advertised support for streaming, push notifications and extended cards. The `card_sha256` digest covers every byte of the response body. A formatting change alone can change it. Treat the inventory as untrusted. Review changes independently before trusting an agent. The command does not verify card signatures, register agents, send tasks or grant permissions.

Discovery uses a five-second timeout, accepts up to 256 KiB of uncompressed `application/json`, and ignores proxy environment variables. It sends no credentials and follows no redirects or links in the card. This pilot excludes tenant-specific interfaces and required extensions. Skill IDs must be unique, start with an ASCII letter or digit and use at most 128 ASCII letters, digits, dots, colons, underscores or hyphens. Other interfaces on the card are never contacted. These constraints apply only to the discovery command.

### Check a reviewed Agent Card (experimental)

Run `elida a2a check POLICY.json` with a **trusted, operator-managed file**. The file selects the HTTPS destination. Keep it outside agent-writable directories. Never use a file from a remote agent or a model as policy.

Independently confirm the endpoint and the exact card revision with the agent owner. Review the entire advertised skill set and capability flags. The following example is disabled. Replace the example values with the reviewed inventory, choose a short expiry and explicitly enable the check.

```json
{
  "agent_id": "catalog-agent",
  "endpoint": "https://agent.example/a2a",
  "enabled": false,
  "expires_at": "2030-01-01T00:00:00Z",
  "inventory": {
    "protocol_version": "1.0",
    "binding": "JSONRPC",
    "card_sha256": "0000000000000000000000000000000000000000000000000000000000000000",
    "skill_ids": ["catalog.read"],
    "streaming": false,
    "push_notifications": false,
    "extended_agent_card": false
  }
}
```

The file limit is 16 KiB. The local agent ID follows the skill ID format. Use an RFC 3339 expiry. Omitted capability flags default to false. Disabled or expired policies prevent lookup. Each check retrieves a fresh card, compares its digest, interface, skills and flags, and checks expiry again. A match prints the local agent ID, digest and expiry. A failed check returns a nonzero exit code and no inventory.

A match applies to that snapshot only. It grants no task access and makes no claim about the publisher's signing key. Set `enabled` to false to withdraw the review for future checks. Review changes independently before replacing a pin.

#### Pin a read-only catalog interface

For an operator-reviewed catalog service, add `"profile": "catalog.read/v1"` to the top level of the policy. This optional ELIDA profile requires exactly one advertised skill, `catalog.read`. Its effective input and output modes must each be exactly `["application/json"]`. Skill-specific modes override the defaults. The pilot supports no agent or skill authentication requirements. Use only an independently controlled service with network access restricted to the trusted host.

Run `elida a2a check POLICY.json` again. A match now also returns `catalog_route` with the local agent ID, UTC expiry and `policy_sha256`. The digest covers the exact policy file, including the destination, binding, card pin, scope, expiry and whitespace. Keep the reviewed file and route together. Recheck after any change.

A route identifies the operator's selection. It cannot prove a remote service honors the read-only contract. This check sends no task and gives no runner permission to act. Omit the profile to perform an ordinary card comparison.

---

## Claude Code / Cursor / AI IDEs

Any AI-powered development tool that uses the Anthropic or OpenAI API can be routed through ELIDA.

### Claude Code

```bash
ANTHROPIC_BASE_URL=http://localhost:8080 claude
```

### Cursor

```bash
OPENAI_BASE_URL=http://localhost:8080 cursor
```

### VS Code + Continue

Set the base URL in Continue's config to point at ELIDA.

### What you get

- Every coding session tracked with full request/response capture
- Policy enforcement on tool calls (block dangerous Bash commands)
- Kill switch if an agent starts deleting files
- Audit trail of everything the AI did in your codebase
