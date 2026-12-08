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
