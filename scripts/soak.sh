#!/bin/sh
# A repeatable workload for ELIDA: matched trials, and an endurance run.
#
#   sh scripts/soak.sh trials   three matched trials, each straight to the
#                               stand-in model API and then through ELIDA in
#                               audit and in enforce mode
#   sh scripts/soak.sh soak     one long run through ELIDA in enforce mode,
#                               with a stalled backend at 25% of the run and
#                               a restart of ELIDA at 50%
#
# Everything runs on loopback in a temporary folder against a deterministic
# stand-in (test/soak), with synthetic prompts. Results are written as JSON
# lines under SOAK_OUT and summarised at the end.
#
# Settings (environment):
#   SOAK_DURATION     each trial (default 60s) or the whole soak (default 24h)
#   SOAK_RATE         requests started per second (default 50)
#   SOAK_CONCURRENCY  most requests in flight at once (default 64)
#   SOAK_SESSIONS     distinct sessions the requests rotate through (default 200)
#   SOAK_STALL        seconds the backend stalls for in the soak (default 20)
#   SOAK_IDLE         session idle timeout used in the soak (default 30s)
#   SOAK_OUT          folder for results (default ./soak-results)
#   SOAK_ELIDA        an ELIDA binary to test (default: built from this checkout)
#
# What this does not cover: an interrupted Redis and a full storage volume.
# Both need infrastructure outside this script and are run by hand; see
# docs/deployment.md. The control endpoint supplies live heap and goroutine
# counts. The workload also records resident memory with ps.
set -eu

mode="${1:-}"
case "$mode" in
  trials | soak) ;;
  *) echo "usage: sh scripts/soak.sh trials|soak" >&2; exit 2 ;;
esac
for tool in curl python3 go; do
  command -v "$tool" >/dev/null 2>&1 || { echo "this script needs $tool" >&2; exit 2; }
done

root=$(cd "$(dirname "$0")/.." && pwd)
rate="${SOAK_RATE:-50}"
concurrency="${SOAK_CONCURRENCY:-64}"
sessions="${SOAK_SESSIONS:-200}"
stall="${SOAK_STALL:-20}"
idle="${SOAK_IDLE:-30s}"
out="${SOAK_OUT:-$root/soak-results}"
if [ "$mode" = trials ]; then duration="${SOAK_DURATION:-60s}"; else duration="${SOAK_DURATION:-24h}"; fi
mkdir -p "$out"
out=$(cd "$out" && pwd)

work=$(mktemp -d)
elida_pid=""
upstream_pid=""
load_pid=""
stop_elida() {
  if [ -n "$elida_pid" ]; then
    kill "$elida_pid" 2>/dev/null || true
    wait "$elida_pid" 2>/dev/null || true
    elida_pid=""
  fi
}
cleanup() {
  [ -z "$load_pid" ] || kill "$load_pid" 2>/dev/null || true
  stop_elida
  if [ -n "$upstream_pid" ]; then
    kill "$upstream_pid" 2>/dev/null || true
    wait "$upstream_pid" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

echo "building..."
(cd "$root" && go build -o "$work/soak" ./test/soak)
elida="${SOAK_ELIDA:-}"
if [ -z "$elida" ]; then
  (cd "$root" && go build -ldflags "-X main.Version=soak-$(git -C "$root" rev-parse --short HEAD)" -o "$work/elida" ./cmd/elida)
  elida="$work/elida"
fi
"$elida" version 2>/dev/null | head -n 1 || "$elida" -version | head -n 1

ports=$(python3 -I -c '
import socket
socks = [socket.socket() for _ in range(3)]
for s in socks: s.bind(("127.0.0.1", 0))
print(" ".join(str(s.getsockname()[1]) for s in socks))
for s in socks: s.close()')
# The ports are space separated on purpose: one argument each.
# shellcheck disable=SC2086
set -- $ports
upstream_port=$1 proxy_port=$2 control_port=$3
upstream="http://127.0.0.1:$upstream_port"
proxy="http://127.0.0.1:$proxy_port"
control="http://127.0.0.1:$control_port"

"$work/soak" upstream -listen "127.0.0.1:$upstream_port" &
upstream_pid=$!

# start_elida <policy mode> <idle timeout>: the shipped standard preset, with
# history stored, as an install that enforces would run it.
start_elida() {
  home="$work/home-$1"
  mkdir -p "$home/data"
  cat > "$home/config.yaml" <<YAML
listen: "127.0.0.1:$proxy_port"
backend: "$upstream"
session:
  timeout: $2
control:
  enabled: true
  listen: "127.0.0.1:$control_port"
storage:
  enabled: true
  path: "$home/data/elida.db"
policy:
  enabled: true
  mode: $1
  preset: standard
YAML
  (cd "$home" && HOME="$work/userhome" ELIDA_HOME="$home" exec "$elida" -config "$home/config.yaml") >> "$out/elida-$1.log" 2>&1 &
  elida_pid=$!
  echo "$elida_pid" > "$work/elida.pid"
  i=0
  until curl -fsS -m 2 "$control/control/health" >/dev/null 2>&1; do
    i=$((i + 1))
    kill -0 "$elida_pid" 2>/dev/null || { echo "ELIDA exited while starting; see $out/elida-$1.log" >&2; exit 1; }
    [ "$i" -lt 150 ] || { echo "ELIDA did not become healthy" >&2; exit 1; }
    sleep 0.2
  done
}

# load <label> <target> <duration> [extra flags]
load() {
  label=$1 target=$2 span=$3
  shift 3
  "$work/soak" load -label "$label" -target "$target" -duration "$span" -rate "$rate" \
    -concurrency "$concurrency" -sessions "$sessions" -out "$out/$mode.jsonl" "$@"
}

seconds_of() { python3 -I -c '
import re, sys
total = 0.0
for value, unit in re.findall(r"([0-9.]+)(h|m|s)", sys.argv[1]):
    total += float(value) * {"h": 3600, "m": 60, "s": 1}[unit]
print(int(total))' "$1"; }

: > "$out/$mode.jsonl"

if [ "$mode" = trials ]; then
  for trial in 1 2 3; do
    echo "trial $trial: direct"
    load "direct-$trial" "$upstream" "$duration" >/dev/null
    for policy_mode in audit enforce; do
      echo "trial $trial: through ELIDA, $policy_mode"
      start_elida "$policy_mode" 5m
      load "$policy_mode-$trial" "$proxy" "$duration" -pid-file "$work/elida.pid" -control "$control" >/dev/null
      stop_elida
    done
  done
  python3 -I - "$out/trials.jsonl" <<'PY'
import json, statistics, sys
runs = {}
for line in open(sys.argv[1]):
    r = json.loads(line)
    if r["kind"] == "summary":
        runs.setdefault(r["label"].rsplit("-", 1)[0], []).append(r)
print()
print(f'{"mode":8} {"req/s":>7} {"errors":>7} {"dropped":>7} {"p50 ms":>8} {"p95 ms":>8} {"p99 ms":>8} {"first byte p95":>15} {"RSS MB":>7}')
med = {}
for name in ("direct", "audit", "enforce"):
    rs = runs.get(name, [])
    if not rs:
        continue
    m = lambda key: statistics.median(r[key] for r in rs)
    med[name] = {k: m(k) for k in ("p50_ms", "p95_ms", "p99_ms", "first_byte_p95_ms")}
    print(f'{name:8} {m("per_sec"):7.1f} {sum(r["errors"] for r in rs):7d} {sum(r["dropped"] for r in rs):7d} {m("p50_ms"):8.2f} {m("p95_ms"):8.2f} {m("p99_ms"):8.2f} {m("first_byte_p95_ms"):15.2f} {statistics.median(r.get("rss_kb", 0) for r in rs) / 1024:7.0f}')
print()
for name in ("audit", "enforce"):
    if name in med and "direct" in med:
        print(f'{name}: p95 overhead {med[name]["p95_ms"] - med["direct"]["p95_ms"]:+.2f} ms, first-byte p95 {med[name]["first_byte_p95_ms"] - med["direct"]["first_byte_p95_ms"]:+.2f} ms (median of the trials, against direct)')
PY
  echo "results: $out/trials.jsonl"
  exit 0
fi

# ------------------------------------------------------------------- soak
total=$(seconds_of "$duration")
[ "$total" -ge 120 ] || { echo "a soak needs at least 2m to place its fault windows" >&2; exit 2; }
start_elida enforce "$idle"
crashed=no
started=$(date +%s)
load soak "$proxy" "$duration" -pid-file "$work/elida.pid" -control "$control" > "$work/load-summary.json" &
load_pid=$!

sleep $((total / 4))
stall_at=$(($(date +%s) - started))
curl -fsS -m 5 -X POST "$upstream/_stall?seconds=$stall" >/dev/null
echo "at ${stall_at}s: the backend stalls for ${stall}s"

sleep $((total / 4))
restart_at=$(($(date +%s) - started))
before=$(date +%s)
kill -0 "$elida_pid" 2>/dev/null || crashed=yes
stop_elida
start_elida enforce "$idle"
restart_seconds=$(($(date +%s) - before))
echo "at ${restart_at}s: ELIDA restarted in ${restart_seconds}s"

if ! wait "$load_pid"; then
  load_pid=""
  echo "workload stopped without a usable result" >&2
  exit 1
fi
load_pid=""
kill -0 "$elida_pid" 2>/dev/null || crashed=yes

# After the traffic stops: a kill is honoured, and idle sessions expire.
curl -s -m 10 -o /dev/null -X POST "$proxy/v1/messages" -H 'X-Session-ID: soak-kill-check' \
  -H 'content-type: application/json' -d '{"model":"soak-model","messages":[{"role":"user","content":"hello"}]}'
curl -fsS -m 10 -X POST "$control/control/sessions/soak-kill-check/kill" >/dev/null
kill_status=$(curl -s -m 10 -o /dev/null -w '%{http_code}' -X POST "$proxy/v1/messages" -H 'X-Session-ID: soak-kill-check' \
  -H 'content-type: application/json' -d '{"model":"soak-model","messages":[{"role":"user","content":"hello"}]}')
idle_seconds=$(seconds_of "$idle")
# The session manager checks timeouts every 30s. Allow a complete sweep
# after the idle threshold, even when SOAK_IDLE is shorter than one sweep.
echo "waiting for idle expiry (up to $((idle_seconds + 40))s)..."
sleep "$idle_seconds"
remaining=40
while :; do
  active_after=$(curl -fsS -m 10 "$control/control/stats" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["active"])')
  [ "$active_after" != 0 ] && [ "$remaining" -gt 0 ] || break
  sleep 1
  remaining=$((remaining - 1))
done

python3 -I "$root/scripts/soak_report.py" "$out/soak.jsonl" "$total" "$stall_at" "$stall" \
  "$restart_at" "$restart_seconds" "$crashed" "$kill_status" "$active_after"
