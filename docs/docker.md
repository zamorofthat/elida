# ELIDA - Edge Layer for Intelligent Defense of Agents

Session-aware reverse proxy for securing AI agent traffic. Think of it as a Session Border Controller (SBC) for AI.

## Features

- **Session Tracking** - Resolve sessions using headers, body fields and client fallbacks
- **Kill Switch** - Instantly terminate runaway or compromised agents
- **Policy Engine** - OWASP LLM Top 10 security rules built-in
- **Multi-Backend** - Route to OpenAI, Anthropic, Mistral, Ollama, etc.
- **WebSocket Support** - Real-time voice agents (OpenAI Realtime, Deepgram)
- **Audit Logging** - Record session history with configurable capture and redaction
- **Dashboard** - Built-in web UI for monitoring sessions

## Quick Start

The packaged config routes Claude models to Anthropic and Mistral models to
Mistral. Its `backends` map takes precedence over the single-backend
`ELIDA_BACKEND` variable. For other providers, mount a
[custom configuration](#multi-backend-configuration).

The container listens on `:9090` internally. These local examples publish
both ports on host loopback. Export a private control key in your shell
before running any example. Choose one container at a time.

```bash
export ELIDA_CONTROL_API_KEY="$(openssl rand -hex 32)"
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  zamorofthat/elida:latest
```

Then configure your AI tools to use `http://localhost:8080` as the API base URL.

## With Policy Engine

```bash
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  zamorofthat/elida:latest
```

## Full Audit Trail (Policy + Storage)

Request capture for all sessions, subject to size limits and redaction.

```bash
docker run -d \
  --stop-timeout 60 \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  -v elida-data:/data \
  -e ELIDA_STORAGE_PATH=/data/elida.db \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  -e ELIDA_STORAGE_ENABLED=true \
  -e ELIDA_STORAGE_CAPTURE_MODE=all \
  zamorofthat/elida:latest
```

## Stopping the Container

On `docker stop` ELIDA waits up to 30 seconds (`ELIDA_SHUTDOWN_TIMEOUT`) for
in-flight requests, then saves and exports every live session. Docker kills
the container after 10 seconds by default, which loses the sessions not yet
saved. When storage or telemetry is enabled, start the container with
`--stop-timeout 60` (or stop it with `docker stop -t 60`), and allow longer
with `ELIDA_STORAGE_CAPTURE_MODE=all` and many live sessions. Sizing guidance
is in the [deployment guide](https://github.com/zamorofthat/elida/blob/main/docs/deployment.md#stopping-elida).

## With OpenTelemetry Export

Export session records to Jaeger, Datadog, etc.:

```bash
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  -e ELIDA_TELEMETRY_ENABLED=true \
  -e ELIDA_TELEMETRY_EXPORTER=otlp \
  -e ELIDA_TELEMETRY_ENDPOINT=otel-collector:4317 \
  zamorofthat/elida:latest
```

## With Redis (Horizontal Scaling)

Use an existing Docker network named `elida-net` with a Redis service named `redis`. Review [Redis expiry and resume limits](configuration.md#redis-session-state) first.

```bash
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  --network elida-net \
  -e ELIDA_SESSION_STORE=redis \
  -e ELIDA_REDIS_ADDR=redis:6379 \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  zamorofthat/elida:latest
```

## Strict Mode for Autonomous Agents

Maximum protection for unattended agents:

```bash
# Generate a random API key
export ELIDA_CONTROL_API_KEY="$(openssl rand -hex 32)"

docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  -v elida-data:/data \
  -e ELIDA_STORAGE_PATH=/data/elida.db \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=strict \
  -e ELIDA_STORAGE_ENABLED=true \
  -e ELIDA_STORAGE_CAPTURE_MODE=all \
  zamorofthat/elida:latest

# Access control API with auth
curl -H "Authorization: Bearer $ELIDA_CONTROL_API_KEY" \
  http://localhost:9090/control/sessions
```

## Control API Authentication

**Recommended for production.** The control API can kill sessions and view captured content - protect it.

```bash
# Generate your own API key (save this somewhere secure)
export ELIDA_CONTROL_API_KEY="$(openssl rand -hex 32)"

# Run with auth enabled (setting the key auto-enables auth)
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  zamorofthat/elida:latest
```

Access the control API with Bearer token:
```bash
# Without auth: 401 Unauthorized
curl http://localhost:9090/control/sessions

# With auth: 200 OK
curl -H "Authorization: Bearer $ELIDA_CONTROL_API_KEY" \
  http://localhost:9090/control/sessions

# Kill a session
curl -X POST -H "Authorization: Bearer $ELIDA_CONTROL_API_KEY" \
  http://localhost:9090/control/sessions/{session_id}/kill
```

**Security best practices:**
- **Don't expose port 9090 publicly** - Bind to localhost only (see below)
- **Use Docker secrets** instead of env vars for sensitive keys in production
- **Enable TLS** for the control API if accessed over a network
- **Rotate keys** periodically and after any suspected compromise

```bash
# Local deployment with authenticated control API
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  zamorofthat/elida:latest
```

## Environment Variables

The table lists binary defaults with the image listener overrides. The
packaged YAML also enables policy and storage. Set the idle timeout with
`session.timeout` in YAML.

| Variable | Description | Default |
|----------|-------------|---------|
| `ELIDA_LISTEN` | Proxy listen address | `:8080` |
| `ELIDA_BACKEND` | Single-backend URL when no backend map is configured | `http://localhost:11434` |
| `ELIDA_CONTROL_LISTEN` | Control API address inside the container | `:9090` |
| `ELIDA_CONTROL_AUTH_ALLOW_INSECURE` | Allow unauthenticated non-loopback control bind. Set to `true` for local Docker use or behind network isolation. | not set |
| `ELIDA_CONTROL_AUTH_ENABLED` | Enable control API auth | `false` |
| `ELIDA_CONTROL_API_KEY` | API key for control API | - |
| `ELIDA_POLICY_ENABLED` | Enable security policies | `false` |
| `ELIDA_POLICY_PRESET` | Preset: `minimal`, `standard`, `strict` | `standard` |
| `ELIDA_POLICY_MODE` | Mode: `enforce` or `audit` | `enforce` |
| `ELIDA_STORAGE_ENABLED` | Enable session history (SQLite) | `false` |
| `ELIDA_STORAGE_CAPTURE_MODE` | Capture mode: `flagged_only` or `all` | `flagged_only` |
| `ELIDA_SESSION_STORE` | Session store: `memory` or `redis` | `memory` |
| `ELIDA_SHUTDOWN_TIMEOUT` | How long to wait for in-flight requests on stop; keep `--stop-timeout` above it | `30s` |
| `ELIDA_REDIS_ADDR` | Redis address for scaling | `localhost:6379` |
| `ELIDA_TELEMETRY_ENABLED` | Enable OpenTelemetry export | `false` |
| `ELIDA_TELEMETRY_EXPORTER` | Exporter: `otlp`, `stdout` | `none` |
| `ELIDA_TELEMETRY_ENDPOINT` | OTLP collector endpoint | `localhost:4317` |

## Endpoints

| Port | Purpose |
|------|---------|
| `8080` | Proxy - point your AI tools here |
| `9090` | Control API & Dashboard |

## Control API

```bash
# Health check
curl http://localhost:9090/control/health

# List active sessions
curl -H "Authorization: Bearer $ELIDA_CONTROL_API_KEY" http://localhost:9090/control/sessions

# Kill a session
curl -X POST -H "Authorization: Bearer $ELIDA_CONTROL_API_KEY" http://localhost:9090/control/sessions/{id}/kill

# View dashboard
open http://localhost:9090/
```

## Multi-Backend Configuration

Mount a config file for advanced routing:

```bash
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_CONTROL_API_KEY \
  -v "$PWD/elida.yaml:/etc/elida/elida.yaml:ro" \
  zamorofthat/elida:latest \
  -config /etc/elida/elida.yaml
```

Example `elida.yaml`:
```yaml
listen: ":8080"
backends:
  openai:
    url: "https://api.openai.com"
    models: ["gpt-*", "o1-*"]
    default: true
  anthropic:
    url: "https://api.anthropic.com"
    models: ["claude-*"]
  mistral:
    url: "https://api.mistral.ai"
    models: ["mistral-*"]
control:
  enabled: true
  listen: ":9090"
policy:
  enabled: true
  preset: standard
```

## Kubernetes / Helm

```bash
helm install elida ./deploy/helm/elida
```

## Links

- **GitHub**: https://github.com/zamorofthat/elida
- **Documentation**: https://github.com/zamorofthat/elida#readme
- **Helm Chart**: https://github.com/zamorofthat/elida/tree/main/deploy/helm

## Tags

- `latest` - Latest stable release
- `vX.Y.Z` - Specific version
- `main` - Latest from main branch 
