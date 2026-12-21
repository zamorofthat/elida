#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
case "${1:-}" in
  --gpu|--smoke) ;;
  *) exec python3 -B lab.py --help ;;
esac
work=$(mktemp -d)
trap 'rm -f "$work/elida" "$work/fixture"; rmdir "$work"' EXIT
go build -tags kv_events -o "$work/elida" ../../cmd/elida
if [[ $1 == --smoke ]]; then
  go build -tags kv_events -o "$work/fixture" fixture.go
fi
python3 -B lab.py "$@" --bin-dir "$work"
