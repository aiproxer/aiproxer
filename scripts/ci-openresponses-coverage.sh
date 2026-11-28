#!/usr/bin/env bash
set -euo pipefail
out=${1:?usage: ci-openresponses-coverage.sh OUTPUT_DIR TESTED_SHA}
sha=${2:?missing tested SHA}
mkdir -p "$out"
gate=$(mktemp -d)
trap 'rm -r "$gate"' EXIT
go build -o "$gate/coverage-gate" ./tools/coverage-gate
measure() {
  local name=$1 pkg=$2 floor=$3
  shift 3
  local profile="$out/$name.coverprofile" summary="$out/$name.summary.txt"
  go test "$@" -covermode=atomic -coverprofile="$profile" "$pkg"
  go tool cover -func="$profile" > "$summary"
  printf 'tested_sha=%s\npackage=%s\n' "$sha" "$pkg" >> "$summary"
  "$gate/coverage-gate" -func "$summary" -threshold "$floor" -name "$pkg"
}
measure refclient-openresponses ./internal/refclient/openresponses 90
measure refbackend-openresponses ./internal/refbackend/openresponses 90
measure protocols-openresponses ./internal/plugins/protocols/openresponses 84.2
# Aggregate repeated serialized runs for the timing-sensitive websocket tests.
measure frontends-openresponses ./internal/plugins/frontends/openresponses 79.7 -p=1 -parallel=1 -count=3
measure backends-openresponsescompat ./internal/plugins/backends/openresponsescompat 83.0
