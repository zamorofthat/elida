#!/usr/bin/env bash
# Never use a developer's Redis. The integration suite deletes test keys.
set -euo pipefail
slot="${1:-${AGENT_ID:?Missing HAR slot}}"
log="${HAR_HARNESS_DIR:?}/artifacts/integration-tests/agent-$slot.log"
mkdir -p "$(dirname "$log")"

run_integration() (
  instance="$(docker run -d --rm --read-only --cap-drop=ALL --security-opt=no-new-privileges \
    --user=65534:65534 --tmpfs /data:rw,noexec,nosuid,size=16m,mode=1777 \
    -p 127.0.0.1::6379 --entrypoint redis-server redis:7-alpine --save '' --appendonly no)"
  trap 'docker stop -t 2 "$instance" >/dev/null' EXIT
  REDIS_ADDR="$(docker port "$instance" 6379/tcp)"
  [[ "$REDIS_ADDR" =~ ^127\.0\.0\.1:[0-9]+$ ]] || { echo "Invalid Redis binding" >&2; exit 1; }
  export REDIS_ADDR
  for attempt in {1..30}; do
    if docker exec "$instance" redis-cli ping | grep -qx PONG; then break; fi
    sleep 0.2
  done
  docker exec "$instance" redis-cli ping | grep -qx PONG
  echo "Running integration tests with isolated Redis on $REDIS_ADDR"
  "${GO_BIN:-go}" test -race -count=1 -v ./test/integration/... 2>&1 | tee "$log"
  if ! grep -q '^--- PASS: TestRedis' "$log" || grep -Eq '^[[:space:]]*--- SKIP: TestRedis' "$log"; then
    echo "Redis integration tests missing or skipped in $log" >&2
    exit 1
  fi
)
run_integration

# A configured Kerno suite must also pass. Only the explicit Kerno line
# requires a suite in a checkout that has never configured one.
if [[ -d "${WORK_DIR:?}/.kerno/scenarios" || -d "$HAR_HARNESS_DIR/../.kerno/scenarios" ]]; then
  exec "$HAR_HARNESS_DIR/stages/backend-validation.sh" "$slot"
fi
echo "No Kerno suite configured. Integration tests passed. Log at $log"
