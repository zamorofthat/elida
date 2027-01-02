# Correction log

Every correction given to a coding agent in this repository is logged here. The goal is to turn each one into a check or a design change, so it stops depending on an agent reading a rule. Prose in `AGENTS.md` is for what needs judgment; a rule that a check now enforces is deleted from it.

A correction seen twice gets a proposed check. Each check's error message says what is wrong and what to fix instead.

## Fields

| Field | Meaning |
| --- | --- |
| What the agent did | The mistake, concretely |
| What was wanted | The correct behaviour |
| Seen | How many times it has happened |
| Fix type | Check, setting, design change, or prose |
| Status | Logged, enforced, or backlog cleaned |

## Log

| What the agent did | What was wanted | Seen | Fix type | Status |
| --- | --- | --- | --- | --- |
| Left the squash title as the branch name (`Feat/translate…`), so no release fired | `type(scope): subject` titles | 2 (#275, #276) | Check | Enforced: PR-title check (#281) |
| Promoted staging to main with the wrong merge type | A merge commit, so the release reads each staging commit | 1 | Setting | Logged: allow only merge commits into main |
| Ran `git commit --amend` on top of a merge commit made in the GitHub UI, rewriting it | Never rewrite a commit you did not make | 1 | Prose; possibly a check | Logged; rule in AGENTS.md |
| Based work on, or aimed a PR at, `main` | Branch from and target `staging` | 2 | Prose; Dependabot setting | Partly enforced: Dependabot targets staging (#281) |
| Changed `web/src` without rebuilding the embedded bundle | Rebuild and commit `internal/dashboard/static` | 1 (#279) | Check | Logged |
| Let govulncheck warn instead of fail, so a reachable vulnerability passed every run | Fail on reachable vulnerabilities | 1 (GO-2026-6974) | Check | Enforced (#281) |
| Reported #348 ready from GitHub checks while Entire had an open Low | Check both Entire reviewers on the PR head and report all open findings | 1 | Prose | Logged. Agents run `scripts/entire_review.py` manually before merge |
| Wrote comments that repeat the next line | Delete them, or say why the code does it | 32 found | Check | Backlog cleaned; diff check planned |

## Audit of AGENTS.md

Each rule in `AGENTS.md`, tagged as enforceable (it should become a check) or judgment (it stays as prose).

| Rule | Tag | Enforced by today |
| --- | --- | --- |
| Commit subjects are `type(scope): subject` | Enforceable | PR titles: the PR-title check. Commit subjects: nothing yet |
| Give a ready-to-paste PR title and say to check the squash dialog | Judgment | — (a `pr-handoff` skill is planned) |
| Check Entire before declaring a PR ready and before merging | Judgment | Agents invoke the script and triage findings. CI runs only the script’s offline tests |
| Pick the type by what ships | Judgment | — |
| No Claude attribution in commits or PR text | Enforceable | Nothing yet; a commit-message and PR-body check would cover it |
| Run `make check` before committing; don't bypass the hook | Enforceable | The pre-commit hook (`make hooks`) and the CI build |
| Branch from and target `staging` | Enforceable | Dependabot only; a check on PR base branch would cover the rest |
| Promote staging with a merge commit | Enforceable | Nothing yet; a repository setting would cover it |
| Never rewrite a commit you did not make | Judgment | — |

## Baseline (Dec 7, 2026)

| Measure | Value |
| --- | --- |
| Commits to staging, last 30 days | 157 |
| Reverts | 0; follow-up fixes did occur, such as #277 (bad squash titles) and #279 (stale dashboard bundle) |
| Enabled linters | 10; none of `forbidigo`, `depguard` or `nolintlint` |
| Comment density, Go product code | 27 comment lines per 100 code lines |
| Review rounds per PR, CI duration | Not yet measured |
