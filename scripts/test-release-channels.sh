#!/bin/sh
# A prerelease tag must never move a stable channel. This checks the rule
# (scripts/release-channels.sh) and that the two places a release writes a
# stable alias are still wired to it: the Docker `latest` tag in the release
# workflow and the Homebrew cask upload in .goreleaser.yaml.
#
# Usage: sh scripts/test-release-channels.sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
fail=0

expect() { # <tag> <true|false>
  got=$(sh "$root/scripts/release-channels.sh" "$1")
  if [ "$got" = "stable=$2" ]; then
    echo "ok    $1 -> $got"
  else
    echo "FAIL  $1 -> $got, want stable=$2" >&2
    fail=1
  fi
}

expect v0.36.0 true
expect v1.0.0 true
expect v12.3.45 true
expect v1.0.0-rc.1 false
expect v1.0.0-rc1 false
expect v1.0.0-beta false
expect v1.0.0+build.5 false
expect v1.0 false
expect 1.0.0 false
expect v1.0.0rc1 false
expect v01.0.0 false
expect latest false

wired() { # <file> <text> <what>
  if grep -qF -- "$2" "$root/$1"; then
    echo "ok    $3"
  else
    echo "FAIL  $3: $1 no longer contains: $2" >&2
    fail=1
  fi
}

release=.github/workflows/release.yml
# The workflow's own text is searched for, so the variable must not expand here.
# shellcheck disable=SC2016
wired "$release" 'scripts/release-channels.sh "$GITHUB_REF_NAME"' "the release workflow asks the rule about its tag"
wired "$release" "type=raw,value=latest,enable=\${{ steps.channels.outputs.stable == 'true' }}" "Docker latest is written for a stable tag only"
wired .goreleaser.yaml '(not .Prerelease)' "the Homebrew cask is not uploaded for a prerelease"

# Nothing else may write `latest`: not from a tag, and not from a push to
# main, which lands before any release exists for it.
others=$(grep -n 'value=latest' "$root"/.github/workflows/*.yml | grep -v "steps.channels.outputs.stable == 'true'" || true)
if [ -n "$others" ]; then
  echo "FAIL  a workflow writes Docker latest without the stable-tag rule:" >&2
  echo "$others" >&2
  fail=1
else
  echo "ok    only a stable release writes Docker latest"
fi
exit "$fail"
