# ELIDA development with HAR

Use a free slot from `har env status`. In the launching checkout run
`har env launch <id>` and work in the directory it prints. Launch uses the
checkout's HEAD, so check the base against `origin/staging` first. Existing
slots keep their environment and worktree until explicitly released.

## Slot environment

Install HAR, Node 22, PM2, the Go version in `go.mod`, Bun, golangci-lint
and Docker. Launch downloads Go modules and installs the frozen web lockfile.
One PM2 process builds `./cmd/elida` and runs it with `configs/elida.yaml`.
After Go edits, run `har env agent <id> restart`. After dashboard edits, run
`make web-build` and rebuild the process to pick up the embedded bundle.

Use the resolved values in `.env.agent.<id>`. Port allocation can change
if a port is busy. For new slots the listeners are assigned as follows.

| Listener | Slot variable | URL variables | Purpose |
| --- | --- | --- | --- |
| `ELIDA_CONTROL_LISTEN` | `API_PORT` | `DASHBOARD_URL`, `CONTROL_URL`, `SITE_URL` | Dashboard, control API, health and readiness |
| `ELIDA_LISTEN` | `FE_PORT` | `PROXY_URL` | Agent requests |

Older slots may have reversed HAR labels. The checks read the actual ELIDA
listeners. The app uses loopback, per-slot SQLite history and the standard
policy preset in enforce mode. Never put credentials in the templates.

## Verification

Run `har env verify <id>` for quick checks and `har env verify <id> --full`
after the last edit. The required [verify line](lines/verify/line.json)
orders the [stages](stages.json). The commit gate requires a passing full
run for the current worktree changes.

| Tier | Stage | What must pass |
| --- | --- | --- |
| Quick | `build` | `make check` compiles every package and test binary |
| Quick | `api-health` | Healthy JSON from `/control/health` and a successful `/control/ready` |
| Full | `unit-tests` | Race tests for the CLI, internal packages and unit suite, plus the `kv_events` and `kv_diagnostics` proxy tests |
| Full | `web-tests` | Dashboard tests via `bun run test` |
| Full | `lint` | `golangci-lint run ./...` |
| Full | `agent-usable` | Live dashboard and JS bundle, HTTP 403 with `policy_violation` and both expected actions on a fresh session |
| Full | `integration-tests` | Uncached integration race tests against a disposable Redis and any configured Kerno scenarios |

The smoke request contains two inert text patterns. The standard preset flags
`prompt_injection_ignore_request` and blocks `tool_credential_access` before
forwarding. A provider error or a record from another session fails the test.

Go tests run in UTC with slot-specific app overrides cleared. Full verification
uses Docker to start `redis:7-alpine` on a random loopback port. It ignores
inherited `REDIS_ADDR`, rejects skipped Redis tests and stops only its own
container. Check Docker's active context if the integration stage fails.
CI runs additional checks including security scans, packaging and model tests.

## Kerno

A local `.kerno/scenarios` directory enables scenario validation as part
of full verification. The post-launch hook copies the suite into the slot.
A missing or misbound agent, an empty suite or a failed scenario then fails
verification. Kerno supports one agent per machine. Coordinate before running
`kerno init` in the worktree because this stops the other agent.

Run `har line gate validate --line kerno --agent <id>` for the standalone
check. It always requires a suite. The Go integration stage runs even when
there is no local Kerno setup.

## Results and handoff

Find run history in the launching checkout's `.har/runs/` and per-slot test
logs under `.har/artifacts/`. Keep generated environments, run data and
evidence out of Git. Report the branch, verification result and live URLs.
Wait for approval before completing a session, pushing, or opening a PR.

Run `har env maintain` when the stack changes. Reconcile the configuration,
hooks and stage scripts, then run `har env maintain --finalize` and verify
a fresh slot. Preserve the repository instructions outside the managed HAR
block in `AGENTS.md`.
