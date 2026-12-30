#!/usr/bin/env bash
set -euo pipefail
slot="${1:-${AGENT_ID:?Missing HAR slot}}"
log="${HAR_HARNESS_DIR:?}/artifacts/unit-tests/agent-$slot.log"
mkdir -p "$(dirname "$log")"
echo "Full Go test output at $log"
# Keep failure details visible even when HAR truncates the end of a long run.
run_tests() {
  if ! "${GO_BIN:-go}" test -count=1 "$@" >>"$log" 2>&1; then
    grep -E -- '--- FAIL|^FAIL|^panic:|_test.go:[0-9]+:' "$log" | tail -60 || tail -60 "$log"
    return 1
  fi
}
: >"$log"
run_tests -race ./cmd/elida ./cmd/elida-mcp-runner ./internal/... ./test/unit/...
run_tests -tags kv_events ./internal/proxy -run '^TestKV'
run_tests -race -tags kv_diagnostics ./internal/proxy
tail -3 "$log"
