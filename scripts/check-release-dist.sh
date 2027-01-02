#!/bin/sh
# Check that a GoReleaser dist directory holds what an install needs: one
# archive per supported platform, each listed in checksums.txt with a sha256
# that matches the file, and that the Homebrew cask was generated. Usage: scripts/check-release-dist.sh [dist]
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
for platform in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64 windows_amd64; do
  ext='tar\.gz'
  if [ "$platform" = windows_amd64 ]; then ext=zip; fi
  line=$(grep -E "  elida_[^ ]*_${platform}\.${ext}\$" "$sums" || true)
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

# The Homebrew cask GoReleaser generates for the tap.
cask=$(find "$dist" -name elida.rb -path '*Casks*' | head -n 1)
if [ -z "$cask" ]; then
  echo "no Homebrew cask (Casks/elida.rb) was generated" >&2
  fail=1
else
  for want in 'postflight_steps do' 'if_path_exists "~/.elida/config.yaml"' 'binary "elida"' 'com.apple.quarantine' 'elida init && elida start' 'uninstall launchctl:' '"com.elida.proxy"' '/bin/elida", args: ["start"]'; do
    if grep -qF "$want" "$cask"; then
      echo "ok  cask has: $want"
    else
      echo "the Homebrew cask lacks: $want" >&2
      fail=1
    fi
  done
fi
exit "$fail"
