#!/usr/bin/env bash
# Optional local Linux qualification. Run inside the slot, with no network,
# inherited keys, writable checkout or access to the Docker socket.
set -euo pipefail
slot="${1:-${AGENT_ID:?Missing HAR slot}}"
out="${HAR_HARNESS_DIR:?}/artifacts/mcp-linux/agent-$slot"
mkdir -p "$out"
export COPYFILE_DISABLE=1
modules="$(go env GOMODCACHE)"
# Pass source directories explicitly. Keep the slot environment, repository
# history and the operator's other files outside the test container.
tar -cf - go.mod go.sum cmd internal test | docker run --rm -i \
  --pull=never --network=none --cap-drop=ALL --security-opt=no-new-privileges \
  --user=65534:65534 --workdir=/tmp -e HOME=/tmp -e TZ=UTC -e GOPROXY=off \
  -e GOTOOLCHAIN=local -e GOMODCACHE=/modules -e GOFLAGS=-p=4 \
  --mount "type=bind,source=$modules,target=/modules,readonly" \
  golang:1.27 bash -ec '
    mkdir /tmp/site
    cd /tmp/site
    tar --no-same-owner -xf -
    go version
    go test -race -failfast -count=10 -timeout=40m -v ./test/integration -run "^Test(MCP|AgentControls)"
    # Simulate a CI runner passing an unrelated file to the test process.
    go test -race -count=1 -coverpkg=./internal/... -coverprofile=/tmp/coverage.out -v ./test/integration -run "^Test(MCP|AgentControls)" 142<go.mod
  ' >"$out/results.log" 2>&1 || { tail -20 "$out/results.log"; exit 1; }
if grep -q -- '--- SKIP:' "$out/results.log" || [[ "$(grep -c '^--- PASS: TestMCPEnforcement ' "$out/results.log")" -ne 11 ]]; then
  echo "Incomplete MCP evidence in $out/results.log" >&2
  exit 1
fi
if grep -Fq 'UNTRUSTED private instruction' "$out/results.log"; then
  echo "Private marker in MCP log" >&2
  exit 1
fi
grep '^ok' "$out/results.log"
echo "MCP Linux qualification log at $out/results.log"
