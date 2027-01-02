#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
case "${1:-}" in
  --gpu|--smoke) ;;
  *) exec python3 -B lab.py --help ;;
esac
work=$(mktemp -d)
trap 'rm -f "$work/elida" "$work/fixture"; rmdir "$work"' EXIT
tags=kv_events
runner=lab.py
for arg in "$@"; do
  if [[ "$arg" == --pacing ]]; then
    runner=pacing.py
    tags=kv_events,kv_diagnostics
  elif [[ "$arg" == --diagnose ]]; then
    runner=diagnostics.py
    tags=kv_events,kv_diagnostics
  fi
done
go build -tags "$tags" -o "$work/elida" ../../cmd/elida
if [[ $1 == --smoke ]]; then
  go build -tags kv_events -o "$work/fixture" fixture.go
fi
python3 -B "$runner" "$@" --bin-dir "$work"
