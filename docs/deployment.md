# ELIDA Deployment Guide

## Quick Start

### Docker (Simplest)

```bash
docker run -d \
  -p 8080:8080 \
  -p 127.0.0.1:9090:9090 \
  -e ELIDA_BACKEND=https://api.anthropic.com \
  zamorofthat/elida:latest
```

### Docker Compose (with Redis)

```bash
# Clone the repo
git clone https://github.com/zamorofthat/elida.git
cd elida

# Start full stack
docker-compose up -d

# View logs
docker-compose logs -f elida
```

### Binary (Direct Install)

```bash
# Download latest release
curl -LO https://github.com/zamorofthat/elida/releases/latest/download/elida-linux-amd64
chmod +x elida-linux-amd64
mv elida-linux-amd64 /usr/local/bin/elida

# Run
elida -config /etc/elida/elida.yaml
```

---

## AI Client Configuration

### Claude Code

```bash
# Option 1: Per-session environment variable
ANTHROPIC_BASE_URL=http://localhost:8080 claude

# Option 2: Permanent export (add to ~/.zshrc or ~/.bashrc)
export ANTHROPIC_BASE_URL=http://localhost:8080
```

**Option 3: Settings file (recommended)**

Create or edit `~/.claude/settings.json`:
```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://localhost:8080"
  }
}
```

See [Claude Code LLM Gateway docs](https://code.claude.com/docs/en/llm-gateway) for more options.

### Claude Desktop

Edit `~/Library/Application Support/Claude/claude_desktop_config.json`:

```json
{
  "apiBaseUrl": "http://localhost:8080"
}
```

### OpenAI SDK / ChatGPT CLI

```bash
export OPENAI_BASE_URL=http://localhost:8080
```

### Cursor IDE

Settings → Models → Override OpenAI Base URL → `http://localhost:8080`

### Continue.dev

Edit `~/.continue/config.yaml`:

```yaml
models:
  - name: claude-3-5-sonnet
    provider: anthropic
    apiBase: http://localhost:8080
```

---

## Production Deployment

### Kubernetes (Helm)

```bash
# Add values
cat > values.yaml << EOF
config:
  backend: "https://api.anthropic.com"
  policy:
    enabled: true
    preset: standard
redis:
  enabled: true
EOF

# Install
helm install elida ./deploy/helm/elida -f values.yaml
```

### AWS ECS

See `deploy/ecs/` for CloudFormation templates and task definitions.

### Terraform

See `deploy/terraform/` for AWS infrastructure modules.

### Stopping ELIDA

On `SIGTERM` or `SIGINT` ELIDA stops in two phases:

1. It stops accepting connections and waits up to `shutdown_timeout`
   (default `30s`, env `ELIDA_SHUTDOWN_TIMEOUT`) for in-flight requests to
   finish.
2. It ends every live session: each one is saved to session history (when
   storage is enabled) and exported (OpenTelemetry, OCSF). This phase is
   **not** bounded by `shutdown_timeout`; it takes as long as the sessions
   take to save.

A live session is held in memory until it ends or is flagged. If the
container runtime kills ELIDA before phase 2 finishes, the sessions it had not
reached are missing from history and telemetry. So the runtime must allow more
time than `shutdown_timeout`, and most defaults do not:

| Runtime | Setting | Runtime default | Shipped here |
|---------|---------|-----------------|--------------|
| `docker run` / `docker stop` | `--stop-timeout 60` / `docker stop -t 60` | 10s | set it yourself |
| Docker Compose | `stop_grace_period` | 10s | `60s` in `docker-compose.yaml` and `deploy/docker-compose.prod.yaml` |
| Kubernetes | `terminationGracePeriodSeconds` | 30s | `60` in the Helm chart (`terminationGracePeriodSeconds`) |

60 seconds is `shutdown_timeout` plus 30 seconds for phase 2. If you raise
`shutdown_timeout`, raise the grace period by the same amount.

How long phase 2 takes depends on the capture mode. Measured on v0.32.1
(Apple M1 Max, memory session store, SQLite on a local SSD, redaction on):

- `capture_mode: flagged_only` (default): about 0.5 ms per live session.
  5,000 live sessions were saved in 2.5 s.
- `capture_mode: all`: each session's captured bodies are redacted when the
  session is saved, one session at a time on one core, at about 0.4 ms per KB
  of captured content (roughly 2.6 MB/s). 1,000 live sessions holding 50 KB
  each took 19 s; 100 sessions holding 1 MB each took 37 s. A session can
  hold up to `max_captured_per_session` x 2 x `max_capture_size` (2 MB with
  the defaults).

Treat these as an order of magnitude: a CPU limit below one core (the chart's
default is `500m`) or a slower disk makes it proportionally slower. To size
your own deployment, compare the timestamps of the `shutting down gracefully`
and `ELIDA stopped` log lines on a normal stop. With `capture_mode: all` and
more than a few tens of MB of live captured content, raise the grace period
to match.

---

### Recovering session history

With SQLite storage enabled, ELIDA commits each session ending, its final
events and its integrity metadata in one transaction. Kill takes effect
even if that transaction fails. A successful kill acknowledges enforcement.
Check history separately when you need evidence of persistence.

By default, failed endings stay in memory for retry. The limit is 256
endings or 8 MiB of serialized data per process, whichever comes first.
Graceful shutdown makes one final attempt. A crash or a restart during
a storage outage can lose buffered endings.

#### Recover unreadable session history

When ELIDA needs stored evidence to merge a session ending, invalid JSON in
that evidence aborts the transaction. The existing row and audit events stay
intact. Treating a damaged field as empty could permanently erase evidence.
Retries keep failing until the field is repaired.

The in-memory buffer retries in order per session ID. A damaged row can
delay later endings for that ID. The durable queue replays in one sequence,
so a damaged row at the front can delay other sessions too.

1. Check the write error for the affected history field and preserve the
   damaged data. Follow the [storage outage procedure](#respond-to-a-storage-outage)
   to protect pending endings. Restarting can lose the in-memory buffer.
2. Recover the affected field from a verified copy of the same session
   record. Keep the recovery queue and its replay position intact. Avoid
   clearing the field or deleting the row to make retries succeed.
3. Let ELIDA retry queued endings. Check `history.pending`, `history.recovered`
   and `history.dropped` in [`/control/stats`](api.md). Confirm the recovered
   findings and their event IDs in [session history](session-records.md#evidence-after-a-resume).

#### Enable durable recovery

Set `storage.recovery.enabled` to write each completed session to a local
SQLite queue before committing it to history. Use a dedicated directory
on a separate persistent volume so a full history disk leaves room to
queue endings. Keep the existing `storage.path` for your installation.

```yaml
storage:
  enabled: true
  path: /var/lib/elida/elida.db
  recovery:
    enabled: true
    path: /var/lib/elida/recovery
    max_size: 512MB
    mode: strict
```

Mount the recovery volume at the configured directory before starting
ELIDA. Use one queue per history database and one writer per queue. Protect
the directory and backups like the primary database. Queued records use
the same capture and redaction settings and may contain sensitive data.
ELIDA creates a private `recovery.db` and refuses to start if it cannot
open the queue or its identity conflicts with the history database.

ELIDA replays pending endings in order at startup and retries automatically.
It records the replay position in the transaction that saves history, events
and integrity metadata. A stop between that commit and queue cleanup leaves
only cleanup to repeat. Replay never resends a model request or telemetry.
This protects completed queue writes across process restarts. Active sessions,
individual WebSocket frames and work interrupted before the queue commit
are outside that guarantee.

The queue database defaults to 512 MB. Allow extra disk space for the
SQLite journal. In `strict` mode (the default when enabled), ELIDA pauses
new sessions when the queue reaches 90% of its budget, a queue operation
fails, or available volume space falls to 10% of the budget or less.
The volume check runs on Linux, macOS and Windows. This margin leaves
room for existing sessions to finish but does not reserve physical space.
`best_effort` keeps accepting sessions under pressure. Both modes preserve
kill and terminate. If the queue cannot accept an ending, ELIDA tries a
direct history commit when it can preserve session order. If neither
store can retain the ending, ELIDA logs the loss and increments `dropped`.

#### Respond to a storage outage

1. Keep liveness on `/control/health`. Route traffic away when
   `/control/ready` returns 503. Leave the process running if possible.
2. Check `history` on [`/control/stats`](api.md). Restore write access
   or free space on the affected volume. Failed writes retry every half
   second without incoming traffic. Keep both databases intact.
3. Wait for `pending` to reach zero, `admission_blocked` to clear and
   readiness to return 200. Investigate any increase in `dropped` even
   after recovery. A healthy probe does not undo a loss.
4. Before changing or disabling recovery, drain the queue and stop ELIDA.
   Back up and restore the history database and queue together, including
   SQLite sidecar files. Keep the paired queue if re-enabling recovery.
   An independent restore can leave the replay positions inconsistent.

## Measuring what ELIDA costs and how it holds up

`scripts/soak.sh` is the workload used to measure ELIDA. It runs on one machine, on loopback, against a deterministic stand-in for a model API, with synthetic prompts.

```bash
sh scripts/soak.sh trials   # three matched trials: direct, then through ELIDA in audit and enforce
sh scripts/soak.sh soak     # an endurance run in enforce mode (24h unless SOAK_DURATION says otherwise)
```

`trials` reports throughput, errors, the p50, p95 and p99 latency, the time to the first byte, and ELIDA's memory, and the difference between going through ELIDA and going direct. `soak` stalls the backend a quarter of the way through and restarts ELIDA half way, then checks the error rate outside those windows, median live heap in hour two and the final hour at matched session counts, that a killed session stays refused, and that idle sessions are gone once the traffic stops. The rate, the concurrency, the number of sessions and the length are set by `SOAK_*` variables listed at the top of the script.

Read the numbers for what they are:

- They describe one machine and one workload. Measure on the hardware and at the rate you will run.
- 200 sessions with 50 requests a second is a different load from 200 requests in flight at once. `SOAK_SESSIONS` and `SOAK_CONCURRENCY` set them separately.
- The runner records resident memory from `ps`, plus live heap and goroutines from `/control/stats?runtime=1`. It includes missed arrivals in the steady error rate. A run under 24 hours can only verify recovery. A full run needs at least 95% of its samples, matched active session counts, less than 0.1% steady errors and at most 10% median heap growth.
- An interrupted Redis and a full storage volume are not in the script. Test those by hand on disposable infrastructure before relying on either.

**Streaming and time to first byte.** Whether a streamed reply reaches the client as it is produced depends on the rules that are on. A rule that blocks or terminates on a tool call, or on response entropy, needs the whole reply before it can decide, so in `enforce` mode the reply is held until it is complete and then sent at once: the client's first byte arrives when the reply ends. The `standard` preset has such a rule, so this is what the shipped enforcing config does. With only text rules that block, a stream is scanned as it is forwarded (`policy.streaming.mode: chunked`, the default); with none that block, or in `audit` mode, it is forwarded untouched and scanned afterwards. A held reply is bounded by `policy.streaming.max_buffer_size` (a larger reply is refused with a 502) and `policy.streaming.buffer_timeout` (a stalled one with a 504).

## Configuration

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `ELIDA_LISTEN` | Proxy listen address | `:8080` |
| `ELIDA_BACKEND` | Default backend URL | `http://localhost:11434` |
| `ELIDA_CONTROL_LISTEN` | Control API address inside the container | `:9090` |
| `ELIDA_POLICY_ENABLED` | Enable security policies | `false` |
| `ELIDA_POLICY_PRESET` | Preset: `minimal`, `standard`, `strict` | - |
| `ELIDA_STORAGE_ENABLED` | Enable session history (SQLite) | `false` |
| `ELIDA_STORAGE_CAPTURE_MODE` | Capture mode: `flagged_only` or `all` | `flagged_only` |
| `ELIDA_SESSION_STORE` | Store: `memory` or `redis` | `memory` |
| `ELIDA_REDIS_ADDR` | Redis address | `localhost:6379` |
| `ELIDA_TLS_ENABLED` | Enable HTTPS | `false` |
| `ELIDA_TELEMETRY_ENABLED` | Enable OpenTelemetry export | `false` |
| `ELIDA_TELEMETRY_EXPORTER` | Exporter: `otlp`, `stdout`, `none` | `none` |
| `ELIDA_TELEMETRY_ENDPOINT` | OTLP collector endpoint | `localhost:4317` |

### Config File

```yaml
listen: ":8080"

backends:
  anthropic:
    url: "https://api.anthropic.com"
    api_key: "${ANTHROPIC_API_KEY}"   # or omit: auto-read from ANTHROPIC_API_KEY
    models: ["claude-*"]
    default: true
  openai:
    url: "https://api.openai.com"
    api_key: "${OPENAI_API_KEY}"      # or omit: auto-read from OPENAI_API_KEY
    models: ["gpt-*", "o1-*"]

# Failover across the backends above when one fails (disabled by default).
# See docs/configuration.md#failover for the full model-rewrite behavior.
failover:
  enabled: true
  fallback_order: [anthropic, openai]   # set explicitly — see recommendation in configuration.md

session:
  timeout: 30m
  header: "X-Session-ID"

policy:
  enabled: true
  preset: standard
  mode: enforce

control:
  enabled: true
  listen: ":9090"
  auth:
    enabled: true
    api_key: "${ELIDA_CONTROL_API_KEY}"

storage:
  enabled: true
  path: "/data/elida.db"
```

---

## Observability

### OpenTelemetry Export

ELIDA can export session records to any OTLP-compatible collector (Jaeger, Grafana Tempo, Datadog, etc.). **Telemetry works independently of SQLite storage** — you can export to OTEL without enabling local persistence.

```bash
docker run -d \
  -e ELIDA_TELEMETRY_ENABLED=true \
  -e ELIDA_TELEMETRY_EXPORTER=otlp \
  -e ELIDA_TELEMETRY_ENDPOINT=otel-collector:4317 \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  zamorofthat/elida:latest
```

Session records exported include:
- Session ID, state, duration, request count
- Bytes in/out
- Policy violations (if any)
- Captured request/response content (if policy flagged)

### Full Audit Trail (SQLite + OTEL)

For compliance or debugging, enable both:

```bash
docker run -d \
  --stop-timeout 60 \
  -v elida-data:/data \
  -e ELIDA_STORAGE_ENABLED=true \
  -e ELIDA_STORAGE_CAPTURE_MODE=all \
  -e ELIDA_TELEMETRY_ENABLED=true \
  -e ELIDA_TELEMETRY_EXPORTER=otlp \
  -e ELIDA_TELEMETRY_ENDPOINT=otel-collector:4317 \
  -e ELIDA_POLICY_ENABLED=true \
  -e ELIDA_POLICY_PRESET=standard \
  zamorofthat/elida:latest
```

`--stop-timeout 60` gives ELIDA time to save its live sessions on
`docker stop`; see [Stopping ELIDA](#stopping-elida).

---

## Security Checklist

- [ ] Enable TLS in production (`ELIDA_TLS_ENABLED=true`)
- [ ] Enable control API authentication (`ELIDA_CONTROL_API_KEY=...`)
- [ ] Use `strict` policy preset for high-security environments
- [ ] Restrict control port (9090) to internal network
- [ ] Enable Redis for horizontal scaling
- [ ] Set up log aggregation for audit trail
- [ ] Enable telemetry export for centralized observability (`ELIDA_TELEMETRY_ENABLED=true`)

---

## Verifying Installation

```bash
# Health check
curl http://localhost:9090/control/health

# View active sessions
curl http://localhost:9090/control/sessions

# View dashboard
open http://localhost:9090/
```

---

## Troubleshooting

### Connection refused on port 8080
- Check if ELIDA is running: `docker ps` or `ps aux | grep elida`
- Check logs: `docker logs elida` or `journalctl -u elida`

### Sessions not appearing
- Verify client is using ELIDA as base URL
- Check `X-Session-ID` header in responses

### Policy blocking requests unexpectedly
- Switch to audit mode: `ELIDA_POLICY_MODE=audit`
- Check flagged sessions: `curl http://localhost:9090/control/flagged`

---

## Links

- [GitHub](https://github.com/zamorofthat/elida)
- [Docker Hub](https://hub.docker.com/r/zamorofthat/elida)
- [Architecture](architecture.md)
- [Security Policy](security.md)
