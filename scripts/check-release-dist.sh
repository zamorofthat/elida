#!/bin/sh
# Check that a GoReleaser dist directory holds what an install needs: one
# archive per supported platform, each listed in checksums.txt with a sha256
# that matches the file. Usage: scripts/check-release-dist.sh [dist]
set -eu

dist="${1:-dist}"
sums="$dist/checksums.txt"
[ -f "$sums" ] || { echo "missing $sums" >&2; exit 1; }

if command -v sha256sum >/dev/null 2>&1; then
  hash() { sha256sum "$1" | cut -d' ' -f1; }
else
  hash() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi

fail=0
for platform in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
  line=$(grep -E "  elida_[^ ]*_${platform}\.tar\.gz\$" "$sums" || true)
  if [ -z "$line" ]; then
    echo "checksums.txt lists no archive for $platform" >&2
    fail=1
    continue
  fi
  want=${line%% *}
  file=${line##* }
  if [ ! -f "$dist/$file" ]; then
    echo "$file is listed but not in $dist" >&2
    fail=1
  elif [ "$(hash "$dist/$file")" != "$want" ]; then
    echo "$file does not match its checksum" >&2
    fail=1
  else
    echo "ok  $file"
  fi
done
exit "$fail"
