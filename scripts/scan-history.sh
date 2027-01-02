#!/usr/bin/env bash
# scan-history.sh BASE_SHA HEAD_SHA. A new ref has no base, so scan all
# ancestors. For pull requests use the common ancestor with the target.
set -euo pipefail
base=$1
head=$2
if [[ ! "$head" =~ ^[0-9a-f]{40}$ || ( -n "$base" && ! "$base" =~ ^[0-9a-f]{40}$ ) ]]; then
  echo 'Expected full commit IDs' >&2
  exit 1
fi
if [[ $(git rev-parse --is-shallow-repository) != false ]]; then
  echo 'Secret scanning requires the complete Git history' >&2
  exit 1
fi

head=$(git rev-parse --verify "$head^{commit}")
args=(git "file://$(git rev-parse --show-toplevel)" --branch="$head")
if [[ -n "$base" && "$base" != 0000000000000000000000000000000000000000 ]]; then
  base=$(git merge-base "$base" "$head")
  if [[ "$base" == "$head" ]]; then
    echo 'No new commits in this range'
    exit 0
  fi
  args+=(--since-commit="$base")
fi

# Findings go to stdout and diagnostic logs can contain sensitive data.
# Print only coverage. --fail alone does not propagate source errors.
log=$(mktemp)
trap 'rm -f "$log"' EXIT
trufflehog "${args[@]}" --no-update --json --results=verified --fail --fail-on-scan-errors \
  >/dev/null 2>"$log" || {
    status=$?
    if [[ $status == 183 ]]; then
      echo 'TruffleHog reported a verified secret. Review the range privately.' >&2
    else
      echo "TruffleHog failed with exit code $status" >&2
    fi
    exit "$status"
  }
if ! jq -es '
  all(.[]; .level != "error") and
  any(.[]; .msg == "finished scanning" and (.chunks | type) == "number" and
      (.bytes | type) == "number" and .chunks > 0 and .bytes > 0)
' "$log" >/dev/null; then
  echo "Secret scan failed or covered no bytes for $head" >&2
  exit 1
fi
jq -r 'select(.msg == "finished scanning") | "Scanned \(.chunks) chunks, \(.bytes) bytes"' "$log"
