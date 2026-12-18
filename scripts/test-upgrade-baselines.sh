#!/bin/sh
# Run scripts/test-upgrade.sh from every released version listed in
# scripts/upgrade-baselines to this checkout. Each baseline is built from its
# own tag, so the old side is the code that release shipped and not this
# checkout under an old version number.
#
# Usage: sh scripts/test-upgrade-baselines.sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
# Called by the EXIT trap below.
# shellcheck disable=SC2329
cleanup() {
  for tree in "$work"/src-*; do
    [ -d "$tree" ] && git -C "$root" worktree remove --force "$tree" >/dev/null 2>&1 || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

echo "building the candidate from this checkout..."
(cd "$root" && go build -ldflags "-X main.Version=candidate-$(git -C "$root" rev-parse --short HEAD)" -o "$work/elida-candidate" ./cmd/elida)

status=0
# One tag per line and a tag holds no spaces, so words are lines here; a
# while-read loop would hand the file to the commands inside as their input.
# shellcheck disable=SC2013
for tag in $(grep -Ev '^[[:space:]]*(#|$)' "$root/scripts/upgrade-baselines"); do
  echo
  echo "=== upgrade from $tag ==="
  if ! git -C "$root" rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
    git -C "$root" fetch -q --depth 1 origin "refs/tags/$tag:refs/tags/$tag" ||
      { echo "FAIL  cannot fetch the tag $tag" >&2; status=1; continue; }
  fi
  tree="$work/src-$tag"
  git -C "$root" worktree add -q --detach "$tree" "$tag"
  (cd "$tree" && go build -ldflags "-X main.Version=${tag#v}" -o "$work/elida-$tag" ./cmd/elida)
  sh "$root/scripts/test-upgrade.sh" "$work/elida-$tag" "$work/elida-candidate" || status=1
done
exit "$status"
