#!/usr/bin/env bash
set -euo pipefail
shard=${1:?usage: ci-root-suite.sh all|heavy|rest|rest-2}
script_dir=$(cd "$(dirname "$0")" && pwd)
listed=$(go list -tags=precommit ./...)
selected=$(printf '%s\n' "$listed" | grep -vE '/internal/archtest(/|$)')
if [[ $shard != all ]]; then
  selected=$(printf '%s\n' "$selected" | bash "$script_dir/ci-suite-shard.sh" "$shard")
fi
[[ -n $selected ]] || { echo "root suite: no packages for $shard" >&2; exit 1; }

skip=TestRuntimebundle_NoCompleteOwnerCallbackEscapes
if [[ ${GOFLAGS:-} =~ -skip=\^\(([^\)]*)\)\$ ]]; then
  skip="${BASH_REMATCH[1]}|$skip"
fi
unit=() integration=()
while IFS= read -r pkg; do
  if [[ $pkg == */internal/infra/runtimebundle ]]; then
    integration+=("$pkg")
  else
    unit+=("$pkg")
  fi
done <<< "$selected"

if ((${#unit[@]})); then
  go test -tags=precommit -ldflags=-w -timeout=25m -skip "^($skip)\$" "${unit[@]}"
fi
if ((${#integration[@]})); then
  go test -tags=precommit,integration -ldflags=-w -timeout=25m -skip "^($skip)\$" "${integration[@]}"
fi
