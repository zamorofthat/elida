# .har — Agent Harness

This directory is the **agent harness** for this repository. It lets AI coding agents (Cursor, Claude Code, Codex, Pi, …) run ELIDA in isolated slots, each with its own git worktree, ports, session history and verification run.

Generated and maintained by [`har`](https://github.com/os-factory/har). Run `har env maintain` when the repo stack changes.

**The harness is how you run this project.** Need the app live — manual testing, a browser session, screenshots? `launch` a slot; don't hand-roll docker/dev-server startup. If a harness command fails, fix the harness or report it — don't silently fall back to ad-hoc commands.

## What's in here

**Yours — the configuration surface** (edit freely; drift tracking records adaptations):

| File | Purpose |
|------|---------|
| `README.md` | This file — index of the harness |
| `harness.env` | Schema-validated config: primary app, ports, agent slot limits, `HARNESS_INFRA_SERVICES`, toolchain provisioning, migrate/seed commands |
| `stages.json` | Registered stages, verification tiers, artifacts, slot limits, gate policy |
| `stages/` | Project-owned stage scripts registered from `stages.json` |
| `hooks/` | Optional lifecycle hooks (`pre-launch.sh`, `post-launch.sh`, `pre-verify.sh`, `pre-teardown.sh`, `post-teardown.sh`) |
| `plugins/` | Optional local plugins (`har plugin create <id>`) |
| `env.template` | Per-agent env vars (expanded into `.env.agent.<id>` at launch) |
| `ecosystem.agent.template.cjs` | The one PM2 process per slot: build `./cmd/elida`, run it with `configs/elida.yaml` |
| `docker-compose.agent.yml` | Empty: ELIDA needs no shared infrastructure |
| `stages/agent-usable.sh` | The "agent usable" smoke (stage `agent-usable`) |
| `hooks/post-launch.sh` | Copies the local Kerno suite (`.kerno/scenarios`, gitignored) into each new slot |
| `lines/verify/` | The verify line: which stages `verify` runs, quick and full |
| `lines/kerno/` | The opt-in Kerno line (not required; never gates commits) |
| `.har/README.md` | Detailed instructions for coding agents |
| `STAGES.md` | Stage registry and script-contract guide |
| `justfile` | Optional shortcuts (requires `just`, not installed by the harness) |
| `stages/readiness.sh` | Stock readiness stage script; unused, since `agent-usable` is its own stage |

**Generated state** (don't edit — `har env eject` vendors `.har/runtime/`):

| File | Purpose |
|------|---------|
| `manifest.json` | Runtime version, profile, checksums — managed by the har CLI |
| `runs/` | Run history from every entry point — `.har/runs/YYYY-MM-DD/HH-mm-ss_<stageId>_agent-<id>.json` (gitignored) |
| `artifacts/` | Stage outputs: reports, traces, screenshots, logs |

## Quick start

**har CLI or MCP:**

```bash
har env launch 1
har env verify 1
har env verify 1 --full
har env teardown 1
```

In Cursor with HAR MCP configured: use `har_launch_environment`, `har_run_verification`, and `har_teardown_environment`.

CLI and MCP are the only entry points. `har env eject` vendors the runtime into
`.har/runtime/` for offline ownership (`node .har/runtime/har.cjs env …`).

Read **`stages.json`** for registered stages and **`lines/verify/line.json`** for the stages verify runs (quick and full).

## Environment

| | |
|--|--|
| **Agent ID** | `<id>` |
| **Control API and dashboard** (`API_PORT`) | `http://localhost:${API_PORT}/` (dashboard) and `/control/*` (API); also `DASHBOARD_URL`, `CONTROL_URL` in `.env.agent.<id>` |
| **Proxy** (`FE_PORT`) | `http://localhost:${FE_PORT}`: point an agent's LLM base URL here; also `PROXY_URL` |
| **History** | `data/elida.db` (SQLite) inside the work dir, created by ELIDA at startup |
| **Work dir** | Fresh session worktree per launch: see the launch output or `.har/slots/agent-<id>.json` |

`har env launch` prints the control listener as **API** and the proxy as **Frontend**. HAR health-checks `http://localhost:${API_PORT}${HARNESS_HEALTH_CHECK_PATH}`, and ELIDA's proxy forwards every path (even `/health`) to a backend, so the control listener has to be the API port.

**Never edit the main checkout**: launch first, then make every edit under the work dir from the launch output. ELIDA is a compiled binary, so edits do not hot-reload: `har env agent <id> restart` rebuilds and restarts it. After a `web/src` change, run `make web-build` in the work dir first, because the slot serves the committed bundle in `internal/dashboard/static`.

The slot runs one process, `har-elida-agent-<id>-elida`. Its environment comes from `.env.agent.<id>` (from `env.template`), which moves the listeners and history file and pins the policy engine to `enforce` with the `standard` preset, so the smoke does not depend on edits to `configs/elida.yaml`.

```bash
har env agent <id> status
har env agent <id> logs
har env agent <id> health
har env agent <id> url
```

## Verification contract

The verify line (`lines/verify/line.json`) runs these stages from `stages.json`. Commands match CI (`.github/workflows/ci.yml`).

| Stage | Tier | Command | CI equivalent |
|-------|------|---------|---------------|
| `build` | quick | `make check`: every package and test binary compiles | The repo's pre-commit build gate |
| `api-health` | quick | `GET /control/health` on `API_PORT` | — |
| `unit-tests` | full | `go test -race -count=1 ./internal/... ./test/unit/...` | Unit Tests job (without coverage) |
| `web-tests` | full | `cd web && bun run test` | Web job (Vitest) |
| `lint` | full | `golangci-lint run ./...` (from `$(go env GOPATH)/bin` when not on `PATH`) | golangci-lint v2.14.0 |
| `agent-usable` | full | `stages/agent-usable.sh` | — |

**CI environment.** The test runner is `ubuntu-latest` with nothing set but `GOEXPERIMENT` (empty, or `simd` on the second leg). The Go stages set `TZ=UTC` (the runner's zone) and `GOEXPERIMENT=` (the default leg). `unit-tests` also blanks every `ELIDA_*` variable the slot sets for the running app (`ELIDA_LISTEN`, `ELIDA_POLICY_PRESET`, …), because ELIDA reads them as config overrides and config tests would otherwise see the slot's values. ELIDA treats an empty override as unset.

**Not in the harness:**
- CI's security scans (govulncheck, gosec, Semgrep, TruffleHog);
- the container smoke and Trivy;
- the Helm checks;
- the injection-model job, which needs a model download;
- the integration suite (`make test-integration`, which needs Redis).

CI still runs them on the PR.

**Kerno** (`backend-validation`) is not on the verify line. It is the opt-in `kerno` line, described below.

## Definition of done

- [ ] `har env verify <id> --full` returns `"status": "pass"` (MCP `har_run_verification` with `full: true`)
- [ ] New behavior has tests: Go tests beside the code or in `test/unit/`, Vitest beside the component in `web/src`
- [ ] After a `web/src` change, `make web-build` was run and `internal/dashboard/static` is committed with it
- [ ] Changes are committed **in the session worktree**, with `type(scope): subject` messages (see `AGENTS.md`)
- [ ] The user got the slot's URLs (`har env agent <id> url`) to try it themselves
- [ ] Present the session handoff (summary, branch, URLs) and **wait** before `complete`, push or a PR

### Session handoff

After full verify and commit, stop and propose next steps. Never run `complete`, `teardown` or `git push`, or open a PR, on your own. In this repository the user opens PRs in the GitHub UI. So once they approve pushing the session branch, hand over a compare URL against **`staging`** (never `main`), a ready-to-paste `type(scope): subject` title, and a description. Then `har env complete <id>` keeps the branch and frees the slot. Prefer `complete` over bare `teardown` when the work succeeded.

Stages are the harness's single vocabulary for checks; authoring guide: `.har/STAGES.md`.

## Readiness

**Agent usable** in ELIDA means an agent can drive the product end to end in its slot:

1. the control API answers `/control/health`;
2. the dashboard page and its JavaScript bundle are served on `API_PORT`;
3. a prompt injection sent through the proxy (`FE_PORT`) is caught by the policy engine, and `/control/flagged` lists that session with `prompt_injection_ignore_request`.

The `agent-usable` stage (`stages/agent-usable.sh`, full tier) checks all three. The smoke's request carries no API key. The policy check runs before forwarding, so the flag is recorded whatever the backend answers: a 401 from the default backend (`api.anthropic.com`), or a gateway error when offline.

- **Credentials:** none for the control API (auth off, loopback only). Proxying real LLM traffic needs the agent's own provider key in the client's environment; never write a key into a file, config or commit.
- **Default data:** none. A fresh slot has no sessions, which is a valid state; ELIDA creates its SQLite schema at startup, so there is no migrate or seed step.
- **Skipped from local dev:**
  - Redis (`session.store: redis`) and the integration suite;
  - the OTel/Jaeger stack (`make run-telemetry`);
  - the injection model (`decision.enabled: false` by default);
  - the `air` live reload (`make dev`), replaced by `har env agent <id> restart`.

  None is needed to run or test ELIDA's default configuration.

## Readiness layers

| Layer | ELIDA | Where it is encoded |
|-------|-------|---------------------|
| Infra ready | Nothing shared to start | `HARNESS_INFRA_SERVICES=""` |
| Slot data ready | `data/elida.db` in the work dir, created by ELIDA | `ELIDA_STORAGE_PATH` in `env.template` |
| Process ready | `har-elida-agent-<id>-elida` online and `/control/health` passes | `har env launch`, the `api-health` stage |
| Agent usable | Dashboard served; an injection through the proxy is flagged and listed | The `agent-usable` stage |

## Run history

Every entry point — `har env …` and MCP — runs the same packaged runtime and writes the same records under the main checkout `.har/runs/YYYY-MM-DD/`.

With git worktree slots, verification runs code in the worktree but run JSON stays in the main repo `.har/runs/`. Each record includes `workDir` when a slot is active.

## For coding agents

1. Read repo [`AGENTS.md`](../AGENTS.md)
2. Read this file and `stages.json` — this file is the harness reference:
   slot environment, readiness, definition of done, project commands
3. Drive the harness with HAR MCP tools or `har env …`; never hardcode ports —
   ask `har env agent <id> url`

## Project commands

```bash
make check                      # compile every package and test binary (pre-commit gate)
go test -race ./internal/... ./test/unit/...   # unit tests, as CI
make test                       # test/unit only, verbose
golangci-lint run ./...         # lint (CI pins v2.14.0)
cd web && bun run test          # dashboard tests
make web-build                  # rebuild the embedded dashboard after a web/src change
make test-integration           # integration suite (starts Redis with docker compose; not in the harness)
```

Run these inside the slot's work dir; `har env verify <id> --full` runs the CI-equivalent set.

## Architecture

Each slot gets its own ports. Defaults follow `BASE + (AGENT_ID × HARNESS_PORT_STEP)`; when a default is busy, `har env launch` scans the slot lane (`STEP` increments) and writes the resolved ports to `.env.agent.<id>` and `.har/slots/agent-<id>.json`.

The bases sit beside ELIDA's own defaults (proxy 8080, control 9090), so a developer's local ELIDA keeps running alongside the slots. The slot count is set in `.har/stages.json` (`agentSlots`, max 3): a slot costs one Go binary and a Go build, so the limit is the machine's CPU during `go test -race`, not memory.

| Listener | Variable | Base | Agent 1 (default) | Agent 2 (default) |
|----------|----------|------|-------------------|-------------------|
| Proxy | `FE_PORT` | `HARNESS_FE_BASE_PORT` | `HARNESS_FE_BASE_PORT + 10` | `HARNESS_FE_BASE_PORT + 20` |
| Control API and dashboard | `API_PORT` | `HARNESS_API_BASE_PORT` | `HARNESS_API_BASE_PORT + 10` | `HARNESS_API_BASE_PORT + 20` |
| Debug (unused by ELIDA) | `DEBUG_PORT` | `HARNESS_DEBUG_BASE_PORT` | `HARNESS_DEBUG_BASE_PORT + 10` | `HARNESS_DEBUG_BASE_PORT + 20` |

## Port & shared services

### Port allocation

| Layer | Scope | Rule | On conflict |
|-------|-------|------|-------------|
| Proxy | Per slot | `HARNESS_FE_BASE_PORT + (AGENT_ID × HARNESS_PORT_STEP)` | Scan `STEP` increments within the slot lane |
| Control API and dashboard | Per slot | `HARNESS_API_BASE_PORT + (AGENT_ID × STEP)` | Same scan policy |
| Debug | Per slot | `HARNESS_DEBUG_BASE_PORT + (AGENT_ID × STEP)` | Same scan policy |

There are no shared infra ports: `HARNESS_INFRA_SERVICES` and `HARNESS_INFRA_PORT_LANES` are empty. Resolved ports may differ from the formula, so always read `.env.agent.<id>` or run `har env agent <id> url`.

### Shared vs per-slot

| Resource | Model | Configuration |
|----------|-------|---------------|
| ELIDA (proxy and control listeners) | One PM2 process per slot, built from the slot's worktree | `HARNESS_PRIMARY_APP=elida`, `ecosystem.agent.template.cjs` |
| Session history | One SQLite file per slot (`data/elida.db` in the work dir) | `ELIDA_STORAGE_PATH` in `env.template` |
| Live sessions | In memory, per process | `configs/elida.yaml` (`session.store: memory`) |
| Shared infrastructure | None | `docker-compose.agent.yml` is empty |

### Do not

- Hardcode slot ports in code, tests or docs: read `.env.agent.<id>`, `har env agent <id> url` or the slot registry
- Start a second ELIDA in your slot (`make run`, `go run ./cmd/elida`): restart the slot's process instead

### Primary app vs shared services

Each slot runs only ELIDA (`HARNESS_PRIMARY_APP=elida`). There are no supporting services to share. The LLM backends ELIDA proxies to are external, and come from `configs/elida.yaml`.

## Kerno backend validation (opt-in line)

The `kerno` line (`lines/kerno/`) re-runs the local Kerno scenario suite against a slot's control API (`SITE_URL`). It is installed but **not required**, so it never gates `verify --full` or a commit:
- the suite lives in the gitignored `.kerno/`;
- it needs a Kerno agent bound to the slot's worktree;
- Kerno allows one agent per machine.

To run it on a slot:

1. Launch the slot. `hooks/post-launch.sh` copies `.kerno/scenarios` from the launching checkout into the work dir.
2. Run `kerno init` **in the work dir**. This stops any other Kerno agent on the machine.
3. Run `har line gate validate --line kerno --agent <id>`. Verdicts land in `.har/artifacts/backend-validation/`.

Details and settings (`KERNO_AGENT_PORT`, `KERNO_APP_ID`, `KERNO_SANDBOX_ENV`) are in `stages/KERNO.md`. Only one slot can validate at a time.

## Do not

- Hand-roll docker/dev-server startup — `launch` is how you run the app (manual testing, browser, screenshots included)
- Work around a failing harness command with ad-hoc setup — fix the harness or report the failure
- Hardcode ports — read `.env.agent.<id>` or run `har env agent <id> url`
- Run raw `docker compose` for shared harness infra — use `har env setup-infra`
- Start other services of the repo in your slot — only the primary app runs per-slot; shared services are already running
- Edit `.env.agent.<id>` or PM2 ecosystem files by hand
- Write an LLM provider key into any file in the work dir; pass it through the client's environment
- Run `verify` before `launch` when health or e2e steps need a running server
- Edit the main checkout — all edits go under the session work dir

## Maintaining this harness

When the project stack changes (new services, different test commands, new env vars):

```bash
har env maintain
```

The authoring agent reconciles the config surface and this README. Review changes before committing.

Customize through the contract — config (`harness.env`), stages (`stages.json` +
`stages/`), hooks (`hooks/`), plugins (`plugins/`). Drive the harness with
`har env …` or MCP. `har env eject` vendors `.har/runtime/` for offline ownership.
`har env doctor` validates the result.

## Session lifecycle

Every `launch` starts a **fresh session**: a new git worktree from the **main
checkout's current HEAD** at
`~/worktrees/<base-branch>-<sha4>-har-agent-<id>-<rand4>`, on a branch of the same name.
Switch that checkout to your intended base before launch. The session is recorded in
`.har/slots/agent-<id>.json` (the slot registry) — status, verify, and teardown resolve
the work dir through it. Make ALL file edits under the work dir printed by launch,
never in the main checkout.

- Occupied slots always block a new launch: `har env complete <id>` (or `teardown <id>`),
  then `har env launch <id>`. A new launch never chooses `main` for you — switch the
  main checkout to your intended base first.
- When every slot is occupied, do not pick one to free on your own. Run
  `har env status` and give the user a slot-by-slot summary: branch, bound work
  unit, what the session achieves, last verify, and whether its commits are merged,
  pushed, or unpushed (`git log <base>..<branch>`, PR state). Recommend which slot
  to close — merged or abandoned work with nothing left to do first; never one with
  unpushed commits — and free it with `complete` / `teardown` only after approval.
- `teardown` removes the worktree but **keeps the session branch** so you can push it
  or open a PR (`--delete-branch` to drop it).
- If launch fails after creating a worktree/env file, the registry records `status: failed`.
  Resume it instead of starting fresh: `har env launch <id> --resume` or `har env recover <id>`.
- `har env complete <id>` finishes a session: reuses the last matching passing
  full validation, then teardown — branch kept. Pass `--verify` to re-run full
  verify if the tree may have changed.
- `--no-worktree` runs the slot from the repo root instead (single-agent mode).
