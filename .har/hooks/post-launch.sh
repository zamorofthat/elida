#!/usr/bin/env bash
# Copy the local Kerno scenario suite into the new slot's worktree, so the
# opt-in `kerno` line (har line gate validate --line kerno --agent <id>) has
# something to run. .kerno/ is gitignored, so a worktree never gets it from git.
# No suite in the launching checkout: nothing to do.
set -euo pipefail
src="$(cd "${HAR_HARNESS_DIR:?}/.." && pwd)/.kerno/scenarios"
dst="${WORK_DIR:?}/.kerno/scenarios"
[ -d "$src" ] || exit 0
[ "$(cd "$src" && pwd -P)" = "$(mkdir -p "$dst" && cd "$dst" && pwd -P)" ] && exit 0
cp -R "$src/." "$dst/"
echo "post-launch: copied the Kerno suite into ${dst}" >&2
