# ELIDA

**Session-aware reverse proxy for AI agents**

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go)](https://go.dev/)
[![CI](https://github.com/zamorofthat/elida/actions/workflows/ci.yml/badge.svg)](https://github.com/zamorofthat/elida/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/zamorofthat/elida/badge)](https://scorecard.dev/viewer/?uri=github.com/zamorofthat/elida)
[![codecov](https://codecov.io/gh/zamorofthat/elida/branch/main/graph/badge.svg?token=BG6KR8BJ9N)](https://codecov.io/gh/zamorofthat/elida)

Think Session Border Controller (SBC) from telecom — but instead of managing VoIP calls, ELIDA sits between your AI agents and model APIs, giving you visibility and control over every session.

---

- **Stop runaway agents mid-session** — kill a session or terminate it to prevent resume. See [resume and storage limits](docs/api.md#kill-block-modes).
- **OWASP LLM Top 10 rules** — prompt injection, PII leaks and tool abuse checked in-line; the standard preset flags most request-side matches and blocks credential leaks and dangerous tool calls
- **Session-aware failover (opt-in)** — retry eligible requests on another backend and pin the session after success. [Cross-format translation](docs/configuration.md#failing-over-to-another-api) requires a separate opt-in and an allowlist.
- **AI Session Detail Records** — reconstruct full human/agent session timelines, not just isolated tool calls
- **Real-time dashboard** — watch every request, token burn, and policy violation as it happens

## 30-Second Quickstart

The packaged configuration routes Claude models to Anthropic. Start the
container with a private control key and both ports on host loopback.

```bash
export ELIDA_CONTROL_API_KEY="$(openssl rand -hex 32)"
docker run -d -p 127.0.0.1:8080:8080 -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY zamorofthat/elida:latest
curl -fsS http://127.0.0.1:9090/control/health
```

Once the health check succeeds, run `ANTHROPIC_BASE_URL=http://127.0.0.1:8080 claude`
with your usual provider credentials. Use the control key for the
[dashboard](http://127.0.0.1:9090). For OpenAI or another provider, configure
the [backend map](docs/docker.md#multi-backend-configuration).

Prefer not to use Docker? See [Install ELIDA on your computer](docs/install.md) for the `elida` command and its background service. For [automatic local client setup](docs/install.md#connect-claude-code-or-codex), run `elida setup` once, then `elida run claude` or `elida run codex`.

![ELIDA Dashboard](docs/images/elidascreenshot.png)

## How It Works

```
              ┌─────────────────────────────────────────┐
              │                 ELIDA                    │
              │                                         │
              │  ┌───────────┐   ┌──────────────────┐   │
 Agents ──────┼─▶│   Proxy   │──▶│  Multi-Backend   │───┼──▶ OpenAI
              │  │  Handler  │   │     Router       │   │──▶ Anthropic
              │  └─────┬─────┘   └──────────────────┘   │──▶ Ollama
              │        │                                │──▶ Mistral
              │  ┌─────▼─────┐   ┌──────────────────┐   │
              │  │  Session  │   │   Control API    │───┼──▶ :9090
              │  │  Manager  │   │   + Dashboard    │   │
              │  └─────┬─────┘   └──────────────────┘   │
              │        │                                │
              │  ┌─────▼─────┐   ┌──────────────────┐   │
              │  │  Policy   │   │    Telemetry     │   │
              │  │  Engine   │   │  (OTEL/SQLite)   │   │
              │  └───────────┘   └──────────────────┘   │
              └─────────────────────────────────────────┘
```

Every request flows through session tracking and policy evaluation before reaching backends. Sessions are first-class — you can inspect, pause, or kill any agent session via the control API or dashboard.

## Key Features

### Session Control
- **Kill switch** — terminate any session via API or dashboard
- **Idle timeouts** — auto-expire inactive sessions (default: 5m)
- **Kill block** — prevent killed sessions from reconnecting (duration, until-hour-change, or permanent)
- **Session-aware routing** — sticky sessions across multi-backend configurations

### Security
- **Policy rules** mapped to OWASP LLM Top 10 categories; each rule flags, blocks or terminates
- **Prompt injection detection** (LLM01) — pattern-based request scanning; flagged, not blocked, in the standard preset
- **PII and credential detection** (LLM06) — block sensitive data in responses
- **Tool abuse prevention** (LLM07/08) — block dangerous tool calls
- **Risk ladder** — progressive escalation: log → flag → throttle → block → kill
- **Policy presets** — `minimal` (7 rules), `standard` (37), `strict` (55), plus `mcp` and `coding-agent`

### Observability
- **OpenTelemetry** — traces, metrics, and logs via OTLP
- **Real-time dashboard** — Preact UI on the control port
- **AI Session Detail Records** — SQLite-backed session timelines with lifecycle, routing, token usage, policy decisions, kill events, and request/response capture
- **Event stream** — immutable audit trail with PII redaction

### Enterprise
- **Multi-backend routing** — route by model name, header, path, or default
- **Redis session store** — horizontal scaling across instances
- **Helm chart** — production Kubernetes deployment
- **WebSocket support** — voice sessions (OpenAI Realtime, Deepgram, ElevenLabs, LiveKit)

## What ELIDA Is Not

ELIDA watches and controls the traffic between an agent and its model API: it inspects content, redacts, records, and can kill a session. It does not isolate the agent. It does not sandbox code execution, restrict the agent's network, or hold its credentials, and it does not replace those controls. Run it alongside a sandbox or egress policy, not instead of one.

## Configuration

YAML:
```yaml
# configs/elida.yaml
listen: ":8080"
backend: "https://api.anthropic.com"

session:
  timeout: 5m

policy:
  enabled: true
  preset: standard  # minimal | standard | strict
```

Environment variables:
```bash
ELIDA_BACKEND=https://api.anthropic.com \
ELIDA_POLICY_ENABLED=true \
ELIDA_POLICY_PRESET=standard \
./bin/elida
```

Multi-backend:
```yaml
backends:
  anthropic:
    url: "https://api.anthropic.com"
    type: anthropic
    models: ["claude-*"]
    default: true
  openai:
    url: "https://api.openai.com/v1"
    type: openai
    models: ["gpt-*", "o*"]
```

See the [Configuration Guide](docs/configuration.md) for full options.

## Client Examples

```bash
# Claude Code
ANTHROPIC_BASE_URL=http://localhost:8080 claude

# OpenAI Python SDK
export OPENAI_BASE_URL=http://localhost:8080
python my_agent.py

# curl
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $API_KEY" \
  -d '{"model": "gpt-4", "messages": [{"role": "user", "content": "Hello"}]}'
```

## Control API

```bash
# List active sessions
curl http://localhost:9090/control/sessions

# Kill a runaway session
curl -X POST http://localhost:9090/control/sessions/{id}/kill

# View policy violations
curl http://localhost:9090/control/flagged

# Audit event log
curl http://localhost:9090/control/events
```

See the [API Reference](docs/api.md) for all endpoints.

## Documentation

See the [proposed 1.x compatibility contract](docs/stability.md) for the public interfaces, experimental features and upgrade policy.

| Guide | Description |
|-------|-------------|
| [Getting Started](docs/getting-started.md) | Step-by-step tutorial |
| [Configuration](docs/configuration.md) | YAML and environment variable options |
| [API Reference](docs/api.md) | Control API endpoints |
| [Policy Rules](docs/policy-rules-reference.md) | All built-in security rules |
| [Architecture](docs/architecture.md) | Technical deep-dive and SBC analogy |
| [Telco Controls](docs/telco-controls.md) | Risk ladder, token tracking, events |
| [Session Records](docs/session-records.md) | Session tracking and SDR format |
| [Voice Sessions](docs/voice.md) | WebSocket and voice session support |
| [Deployment](docs/deployment.md) | Deployment strategies |
| [Enterprise Deployment](docs/enterprise-deployment.md) | Kubernetes, Helm, fleet management |
| [Enterprise Controls](docs/enterprise-controls.md) | Experimental OIDC, RBAC, approvals, fleet sync, external policy and data residency |
| [Security Controls](docs/security-controls.md) | OWASP/NIST mappings for auditors |
| [Docker](docs/docker.md) | Docker-specific documentation |

## Development

```bash
make build              # Build binary
make test               # Run unit tests
make test-all           # All tests (requires Redis)
make check              # Compile every package and every test binary
make hooks              # Make git run `make check` before every commit and merge
make run-demo           # Run with policy + storage + capture
make docker             # Build Docker image
make up                 # Full stack (Redis + Jaeger + ELIDA)
make dev                # Hot reload (requires air)
```

## License

Apache License 2.0 — See [LICENSE](LICENSE)

## Why "ELIDA"?

Named after my grandmother. Also: **E**dge **L**ayer for **I**ntelligent **D**efense of **A**gents.
