#!/usr/bin/env bash
set -euo pipefail

usage() { echo 'usage: local-ci.sh --plan BASE | --run BASE [EVIDENCE_PARENT]' >&2; exit 2; }
[[ $# -ge 2 && $# -le 3 ]] || usage
mode=$1
case "$mode" in
  --plan) [[ $# == 2 ]] || usage ;;
  --run) [[ $(uname -s) == Linux ]] || { echo 'local-ci: Linux test lanes require a Linux host' >&2; exit 2; } ;;
  *) usage ;;
esac
cd "$(git rev-parse --show-toplevel)"
root=$PWD
head=$(git rev-parse HEAD)
base=$(git merge-base "$head" "$(git rev-parse --verify --end-of-options "$2^{commit}")")
clean() { [[ -z $(git status --porcelain --untracked-files=all) ]]; }
clean || { echo 'local-ci: commit changes before collecting exact-head evidence' >&2; exit 2; }
scope=$(bash scripts/ci-scope.sh --outputs "$base" "$head")
compliance=$(bash scripts/openresponses-compliance-scope.sh "$base" "$head")
coverage=false
if grep -qx 'openresponses_coverage=true' <<< "$scope"; then
  coverage=$(bash scripts/openresponses-coverage-scope.sh "$base" "$head")
elif ! grep -qx 'openresponses_coverage=false' <<< "$scope"; then
  echo 'local-ci: missing OpenResponses coverage scope' >&2
  exit 2
fi

out='<evidence>'
if [[ $mode == --run ]]; then
  parent=$(realpath -m -- "${3:-${XDG_CACHE_HOME:-$HOME/.cache}/aip-local-ci}")
  case "$parent/" in "$root/"*) echo 'local-ci: evidence must be outside the checkout' >&2; exit 2 ;; esac
  mkdir -p "$parent"
  out=$(mktemp -d "$parent/run.XXXXXX")
  echo "local-ci: evidence: $out"
  printf 'head=%s\nbase=%s\n%s\nopenresponses_compliance=%s\nopenresponses_coverage_suite=%s\n' \
    "$head" "$base" "$scope" "$compliance" "$coverage" > "$out/revision.txt"
  finish() {
    local rc=$?
    if ! rm -rf -- "$out/tmp"; then
      echo "local-ci: could not remove scratch: $out/tmp" >&2
      if ((rc == 0)); then rc=1; fi
    fi
    printf "exit=%s\n" "$rc" > "$out/result.txt"
    exit "$rc"
  }
  trap finish EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  mkdir "$out/tmp"
  export TMPDIR="$out/tmp"
  export AIP_GO_SLOT_MODE="${AIP_GO_SLOT_MODE:-hard}"
else
  printf 'head=%s\nbase=%s\n' "$head" "$base"
fi

report() {
  printf '%s\t%s\t%s\n' "$@"
  if [[ $mode == --run ]]; then printf '%s\t%s\t%s\n' "$@" >> "$out/checks.tsv"; fi
}
run() {
  local name=$1 command rc=0 start=$SECONDS
  shift
  printf -v command '%q ' "$@"
  if [[ $mode == --plan ]]; then report PLAN "$name" "$command"; return; fi
  report RUN "$name" "$command"
  "$@" > "$out/$name.log" 2>&1 || rc=$?
  if ((rc != 0)); then
    local verdict=FAIL
    if grep -q '^go guard: resource-blocked:' "$out/$name.log"; then
      verdict=BLOCKED
    fi
    report "$verdict" "$name" "exit=$rc wall=$((SECONDS-start))s log=$out/$name.log"
    if [[ $verdict == BLOCKED ]]; then exit 75; fi
    exit "$rc"
  fi
  report PASS "$name" "wall=$((SECONDS-start))s log=$out/$name.log"
}
scoped() {
  if grep -qx "$1=true" <<< "$scope"; then return 0; fi
  if grep -qx "$1=false" <<< "$scope"; then return 1; fi
  echo "local-ci: missing scope flag $1" >&2
  exit 2
}

without_db=(env -u AIP_TEST_POSTGRES_DSN -u AIP_TEST_POSTGRES_ADMIN_DSN -u AIP_REQUIRE_POSTGRES)
report OMIT hosted 'Hosted orchestration and non-Linux jobs are not reproduced by this command.'
report OMIT additional-workflows 'Check applicable connector, dependency, node-independence and other specialized workflows separately.'
run changed "${without_db[@]}" make dev-test-changed "DEV_BASE=$base" DEV_PLAN=0 DEV_OUTPUT=summary "DEV_EVIDENCE=$out/changed.json"
run contracts make dev-contract-check "DEV_BASE=$base" DEV_PLAN=0
run scope-self-test bash scripts/ci-scope.sh --self-test
run local-ci-self-test bash scripts/test-local-ci.sh
run local-specifics bash scripts/check-local-specifics.sh --range "$base...$head" --commits "$base..$head"
run policy go run ./tools/kiro/kirocheck
if scoped code; then
  run change-size go run ./tools/changesize --base "$base" --head "$head"
  run quarantine go run ./tools/devcheck -task=quarantine
  run manifest bash scripts/check-release-clean.sh --ref "$head"
  run preflight-manifest bash scripts/test-ci-manifest-refs.sh
  run preflight-quality bash scripts/test-quality-checks.sh
  run preflight-owner bash scripts/test-quality-gate-fast-owner-skip.sh
  run preflight-local-specifics bash scripts/test-check-local-specifics.sh
  run preflight-worktree bash scripts/worktree-create.sh --self-test
  run preflight-prepush bash scripts/test-prepush-base.sh
  run preflight-push bash scripts/worktree-push.sh --self-test
  run preflight-delivery bash scripts/pr-status.sh self-test
fi
workflows=$(git diff --name-only "$base" "$head" -- .github/workflows)
if [[ -z $workflows ]]; then
  report SKIP actionlint 'No workflow changes.'
elif command -v actionlint >/dev/null 2>&1; then
  run actionlint bash scripts/check-workflows.sh
else
  report OMIT actionlint 'Not installed: install actionlint v1.7.7 and run bash scripts/check-workflows.sh separately.'
fi

if scoped test; then
  if [[ $mode == --run ]]; then
    quarantine=$(awk '!/^[[:space:]]*#/ && NF == 2 { print $1 }' .github/test-quarantine.txt | paste -sd'|' -)
  else
    quarantine=
  fi
  if [[ -n $quarantine ]]; then
    flags=$(go env GOFLAGS)
    export GOFLAGS="${flags:+$flags }-skip=^($quarantine)\$"
  fi
  run architecture bash -c 'bash scripts/check-crash-safety.sh && go test -timeout=8m ./internal/archtest'
  run linux-portable go test -timeout=8m ./cmd/aipstd ./pkg/credpool ./pkg/aipapi ./pkg/aipsdk/... ./pkg/streampump
  run linux-build go build -o /dev/null ./cmd/aipstd
  run root-suite "${without_db[@]}" bash scripts/ci-root-suite.sh all
  run owner go test -count=1 -tags=precommit -timeout=25m -run '^TestRuntimebundle_NoCompleteOwnerCallbackEscapes$' ./internal/infra/runtimebundle/
  run product make verify-product "PRODUCT_SMOKE_EVIDENCE=$out/product"
  run lint bash scripts/lint-all-modules.sh --base "$base"
  run vuln make vuln
  run db-parity make test-db-parity
else
  report SKIP test 'CI scope has no test-relevant paths.'
fi
if scoped billing_schema; then run billing-schema make test-billing-schema; fi
if scoped proto; then run proto bash scripts/proto-check.sh; fi
if scoped os_sensitive; then report OMIT platform-certification 'Native platform and pinned-source certification require separate evidence.'; fi
if scoped test_cost; then report OMIT test-cost 'Run the dedicated test-cost workflow checks separately.'; fi

run oss-build go run ./tools/ossexport -rev "$head" -out "$out/tmp/aiproxer.tar" -extract-dir "$out/tmp/oss-export"
run oss-suite "${without_db[@]}" bash scripts/ci-oss-suite.sh all "$out/tmp/oss-export"
case "$compliance" in
  true) run openresponses-official make test-openresponses-compliance ;;
  false) report SKIP openresponses-official 'Outside compliance scope.' ;;
  *) exit 2 ;;
esac
case "$coverage" in
  true) run openresponses-coverage bash scripts/ci-openresponses-coverage.sh "$out/coverage" "$head" ;;
  false) report SKIP openresponses-coverage 'Outside coverage scope.' ;;
  *) exit 2 ;;
esac
if [[ $(git rev-parse HEAD) != "$head" ]] || ! clean; then
  echo 'local-ci: source changed during verification' >&2
  exit 2
fi
