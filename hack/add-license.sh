#!/usr/bin/env bash
# Prepends the Apache-2.0 header from hack/boilerplate.go.txt to every Go file
# that does not carry it yet.
set -euo pipefail
cd "$(dirname "$0")/.."
year="$(date +%Y)"
git ls-files -co --exclude-standard -- '*.go' | while read -r f; do
  [ -f "$f" ] || continue
  if ! grep -q 'Licensed under the Apache License' "$f"; then
    { sed "s/YEAR/${year}/" hack/boilerplate.go.txt; echo; cat "$f"; } > "$f.tmp"
    mv "$f.tmp" "$f"
  fi
done
