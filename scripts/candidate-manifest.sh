#!/bin/sh
# Describe a release candidate built by `goreleaser release --snapshot`, and
# refuse one that does not carry the pinned injection model.
#
# For each archive in <dist> it unpacks models/injection and runs
# scripts/models/verify.sh on it, so every archive is shown to ship the
# pinned model and not a stand-in. It then writes <out>/candidate.txt: the
# source commit and tree, the model pins, the tool versions and the sha256 of
# every packaged file. Nothing is published; the file is evidence to keep
# with the build.
#
# Usage: scripts/candidate-manifest.sh [dist] [out]
set -eu

dist="${1:-dist}"
out="${2:-$dist}"
root=$(cd "$(dirname "$0")/.." && pwd)
[ -f "$dist/checksums.txt" ] || { echo "missing $dist/checksums.txt" >&2; exit 1; }
mkdir -p "$out"

if command -v sha256sum >/dev/null 2>&1; then
  hash() { sha256sum "$1" | cut -d' ' -f1; }
else
  hash() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# 1. Every archive ships the pinned model.
found=0
for archive in "$dist"/elida_*.tar.gz "$dist"/elida_*.zip; do
  [ -f "$archive" ] || continue
  found=$((found + 1))
  name=$(basename "$archive")
  dir="$work/$found"
  mkdir -p "$dir"
  case "$name" in
    *.zip) unzip -q "$archive" 'models/injection/*' -d "$dir" 2>/dev/null || true ;;
    *) tar -xzf "$archive" -C "$dir" models/injection 2>/dev/null || true ;;
  esac
  if [ ! -f "$dir/models/injection/manifest.json" ]; then
    echo "$name carries no models/injection/manifest.json" >&2
    exit 1
  fi
  if ! "$root/scripts/models/verify.sh" "$dir/models/injection" >"$work/verify.log" 2>&1; then
    cat "$work/verify.log" >&2
    echo "$name carries a model that does not match scripts/models/pins.env" >&2
    exit 1
  fi
  echo "ok  $name carries the pinned model"
done
[ "$found" -gt 0 ] || { echo "no archives in $dist" >&2; exit 1; }

# 2. The record.
version_of() { "$@" 2>/dev/null | head -n 1 || true; }
{
  echo "# ELIDA candidate record"
  echo "source_commit=$(git -C "$root" rev-parse HEAD)"
  echo "source_tree=$(git -C "$root" rev-parse 'HEAD^{tree}')"
  # On a pull request the checkout is GitHub's merge of the branch into its
  # base; the branch head is recorded as well.
  echo "pull_request_head=${CANDIDATE_HEAD_SHA:-}"
  echo "ref=${GITHUB_REF:-local}"
  echo "run=${GITHUB_RUN_ID:-local}"
  echo "built_at_utc=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo
  echo "# model pins (scripts/models/pins.env)"
  grep -E '^(PINNED_DEFENDER_COMMIT|MODEL_ONNX_SHA256|MANIFEST_SHA256)=[0-9a-f]+$' "$root/scripts/models/pins.env"
  echo
  echo "# tools"
  echo "go=$(version_of go version)"
  echo "goreleaser=$(goreleaser --version 2>/dev/null | grep -E '^GitVersion' | tr -s ' ' | cut -d' ' -f2 || true)"
  echo "syft=$(syft version 2>/dev/null | grep -E '^Version' | tr -s ' ' | cut -d' ' -f2 || true)"
  echo "bun=$(version_of bun --version)"
  echo
  echo "# sha256 of every packaged file"
  for f in "$dist"/elida_* "$dist"/checksums.txt "$root"/build/release/models-injection-v5-fp32.tar.gz; do
    [ -f "$f" ] || continue
    echo "$(hash "$f")  $(basename "$f")"
  done
} > "$out/candidate.txt"
echo "wrote $out/candidate.txt"
