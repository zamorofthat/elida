#!/bin/sh
# Say whether a release tag may move the stable channels: the Docker `latest`
# alias and the Homebrew cask. Only a plain vMAJOR.MINOR.PATCH tag may. A
# prerelease such as v2.0.0-rc.1, or anything else, is published under its
# own version only.
#
# Prints stable=true or stable=false, in the form $GITHUB_OUTPUT takes.
# Usage: scripts/release-channels.sh <tag>
set -eu

tag="${1:?usage: scripts/release-channels.sh <tag>}"
if printf '%s\n' "$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
  echo "stable=true"
else
  echo "stable=false"
fi
