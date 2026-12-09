<!-- entire-agent:begin -->
Read .entire/agent-guide.md for this repository's workflow, source inspection, and verification guidance.
@.entire/agent-guide.md
<!-- entire-agent:end -->

# Working on ELIDA

Rules for any coding agent in this repository (Claude Code reads them through CLAUDE.md; Pi, Codex and others read this file). Each rule is tagged in `docs/corrections.md` as enforced by a check or kept as judgment; a rule that a check enforces is removed from here.

## Branches

- Base work on `origin/staging` and open pull requests against `staging`, never `main`.
- `staging` is promoted to `main` with a merge commit, never a squash, so semantic-release reads each commit on staging.
- Never amend, rebase or force-push a commit you did not make, including a merge commit made in the GitHub UI.

## Commit and PR title format (drives releases)

Releases are cut by semantic-release on every push to `main` (`.releaserc`, default commit-analyzer preset). Only `feat`, `fix` and `perf` types produce a release; `feat` bumps minor, `fix`/`perf` bump patch. Anything else is ignored.

- Every commit subject must be `type(scope): subject` (e.g. `fix(deps): ...`, `feat(telemetry): ...`). Allowed types: feat, fix, perf, docs, test, chore, refactor, ci, build.
- PRs are squash-merged, and GitHub uses the PR title as the commit on `main`, defaulting it to the branch name (`feat/foo-bar` becomes `Feat/foo bar`, which the analyzer ignores and so no release fires). So whenever you hand over a PR description or compare URL, also give a ready-to-paste PR title in the same `type(scope): subject` form, and tell the user to check the squash dialog title before merging.
- Pick the type by what ships: a user-visible feature is `feat`, a bug or dependency/security fix is `fix`. Don't label a shipping change `chore` or `docs` if it should release.
- Never add Claude attribution (Co-Authored-By, session trailers, "Generated with Claude Code") to commits or PR text.

## Compile before you commit

Every commit that stages Go code, merge commits included, must leave the module compiling: run `make check` (builds every package and every test binary) before committing. `make hooks` installs that check into the clone's pre-commit and pre-merge-commit hooks; do not bypass it with `--no-verify` or `ELIDA_SKIP_BUILD_GATE=1`. Conflict resolution is how declarations go missing, so after resolving a merge conflict run `make check` before committing even if the hook is not installed.

<!-- har:agent-environment:start -->

## HAR / agent environment

This repository uses a `.har/` harness. It is **how you run and verify this
project** — launch a slot for live apps, browsers and screenshots; never
hand-roll docker or dev-server startup. If a harness command fails, fix the
harness or report it; do not fall back to ad-hoc commands.

1. **Launch first** — `har_launch_environment` / `har env launch <id>`. Make ALL
   edits under the returned **work dir**, never the main checkout. Bind tracker
   work with `--work-id` / `--work-url` when the task names an issue.
2. **Verify before done** — `har_run_verification` (`full: true`) /
   `har env verify <id> --full`. Commit in the session worktree.
3. **Stop at handoff** — report summary, session branch and preview URLs, then
   wait. Never autonomously `complete`, `teardown`, push, or open a PR.
4. **All slots taken?** Occupied slots always block a launch, and you never free
   one yourself. Run `har env status`, then show the user every slot — branch,
   work unit, what it achieves, last verify, and whether its commits are merged,
   pushed or unpushed — and recommend which to close: merged or abandoned work
   with nothing left to do first; never one with unpushed commits. On approval:
   `complete` / `teardown <id>`, then launch.

Customize the harness only through `harness.env`, `stages.json` + `.har/stages/`,
`.har/hooks/` and `.har/plugins/` — there is no generated `.har/*.sh` entry-point
surface.

Full detail — slot environment, readiness, definition of done, project commands,
commit gate: [`.har/README.md`](.har/README.md) and [`.har/stages.json`](.har/stages.json).

<!-- har:agent-environment:end -->

## ELIDA in a HAR slot

Project notes for the harness above; `har env maintain` rewrites only the marked block.

- **One process,** `har-elida-agent-<id>-elida` under PM2: it builds `./cmd/elida` from the work dir and runs it with `configs/elida.yaml`. After editing Go code, `har env agent <id> restart` rebuilds and restarts it.
- **Two listeners,** with ports from `.env.agent.<id>` (never hardcode them; `har env agent <id> url` prints them): `API_PORT` is the control API (`/control/*`) and the dashboard (`/`), and `FE_PORT` is the proxy, where an agent's LLM base URL points. The env file also has them as `DASHBOARD_URL`, `CONTROL_URL` and `PROXY_URL`.
- **State:** sessions are in memory, and history is `data/elida.db` inside the work dir, so each slot starts empty. There is no shared infrastructure.
- **Credentials:** the control API has auth off and listens on loopback, so it needs none. Proxying real LLM traffic needs your own provider key in the client's environment; never write a key into a file, config or commit.
- **Dashboard changes:** the slot serves the committed bundle, so after a `web/src` change run `make web-build` in the work dir and restart the slot.
- **Done** means `har env verify <id> --full` passes, plus the rules above (staging base, `type(scope)` subjects, `make check`). The commit gate refuses a slot commit until it does. Kerno validation is an opt-in line that never gates commits; see `.har/README.md`.
- **Launch starts from the main checkout's HEAD:** keep that checkout on current `staging` before launching.
