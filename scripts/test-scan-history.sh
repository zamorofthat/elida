#!/usr/bin/env bash
# Run the actual scanner on harmless commits. Also exercise bad scanner
# results without putting a credential or a finding in CI logs.
set -euo pipefail
scan="$(cd "$(dirname "$0")" && pwd)/scan-history.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
git init -q
git config user.email tests@example.invalid
git config user.name ELIDA
echo first > sample
git add sample
git commit -qm 'test(ci): create a baseline'
base=$(git rev-parse HEAD)
echo 'Synthetic fixture for checking scanner coverage.' >> sample
git commit -qam 'test(ci): change a line'
head=$(git rev-parse HEAD)

reject() {
  if bash "$scan" "$@" > "$work/log" 2>&1; then
    echo "unexpected success for $*" >&2
    exit 1
  fi
  if grep -q private-finding "$work/log"; then
    echo "scanner output leaked" >&2
    exit 1
  fi
}

# A single-commit push, the first push of a branch and a divergent PR.
bash "$scan" "$base" "$head"
bash "$scan" 0000000000000000000000000000000000000000 "$head"
git checkout -qb target "$base"
echo target > target
git add target
git commit -qm 'test(ci): advance target branch'
bash "$scan" "$(git rev-parse HEAD)" "$head"
reject 1111111111111111111111111111111111111111 "$head"
reject "$base" 1111111111111111111111111111111111111111
git clone -q --depth=1 "file://$work" shallow
(cd shallow && reject "$base" "$(git rev-parse HEAD)")

mkdir bin
cat > bin/trufflehog <<'STUB'
#!/bin/sh
echo private-finding
echo "$SUMMARY" >&2
exit "$STATUS"
STUB
chmod +x bin/trufflehog
export PATH="$work/bin:$PATH" STATUS=0
export SUMMARY='{"msg":"finished scanning","chunks":0,"bytes":0}'
reject "$base" "$head"
SUMMARY='{"msg":"running source"}'
reject "$base" "$head"
SUMMARY='{"msg":"finished scanning","chunks":1,"bytes":12}'
STATUS=183
reject "$base" "$head"
STATUS=0
bash "$scan" "$base" "$head" > "$work/log" 2>&1
if grep -q private-finding "$work/log"; then exit 1; fi
echo "scanner coverage checks passed"
