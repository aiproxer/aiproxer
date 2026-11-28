#!/usr/bin/env bash
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
fixture=$(mktemp -d)
trap 'rm -r "$fixture"' EXIT
mkdir -p "$fixture/bin" "$fixture/repo/scripts"
cat > "$fixture/bin/go" <<'STUB'
#!/usr/bin/env bash
case "$1" in
list)
  printf '%s\n' example.org/cmd example.org/internal/archtest example.org/internal/infra/runtimebundle
  exit "${FAKE_LIST_EXIT:-0}"
  ;;
test) printf '%s\n' "$*" ;;
*) exit 2 ;;
esac
STUB
chmod +x "$fixture/bin/go"
export PATH="$fixture/bin:$PATH" GOFLAGS='-skip=^(TestQuarantined)$'

bash "$scripts/ci-root-suite.sh" all > "$fixture/tests"
[[ $(wc -l < "$fixture/tests") -eq 2 ]]
grep -qE '^test -tags=precommit .*TestQuarantined.* example.org/cmd$' "$fixture/tests"
grep -qE '^test -tags=precommit,integration .* example.org/internal/infra/runtimebundle$' "$fixture/tests"
if grep -q '/internal/archtest' "$fixture/tests"; then exit 1; fi
if FAKE_LIST_EXIT=6 bash "$scripts/ci-root-suite.sh" all > "$fixture/tests"; then
  echo 'failed discovery was accepted' >&2
  exit 1
fi
[[ ! -s "$fixture/tests" ]]

if [[ $(uname -s) == Linux ]]; then
  env -u CI -u GITHUB_ACTIONS make -n -C "$scripts/.." dev-test-changed qa-tests > "$fixture/make-plan"
  if grep -q -- '--aip-resource-loopback' "$fixture/make-plan"; then
    echo 'local Make test targets must not take a suite-wide loopback lock' >&2
    exit 1
  fi
fi

cd "$fixture/repo"
git init -q
git -c user.name=Test -c user.email=test@example.org commit --allow-empty -qm base
base=$(git rev-parse HEAD)
printf 'package fixture\n' > fixture.go
git add fixture.go
git -c user.name=Test -c user.email=test@example.org commit -qm head
cp "$scripts"/{ci-scope,gomod-scope,openresponses-compliance-scope,openresponses-coverage-scope}.sh scripts/
git add scripts
git -c user.name=Test -c user.email=test@example.org commit -qm scripts
bash "$scripts/local-ci.sh" --plan "$base" > "$fixture/plan"
grep -qx "head=$(git rev-parse HEAD)" "$fixture/plan"
grep -q $'^PLAN\tchanged\t' "$fixture/plan"
grep -q $'^PLAN\troot-suite\t.*bash scripts/ci-root-suite.sh all' "$fixture/plan"
grep -q $'^PLAN\toss-suite\t.*bash scripts/ci-oss-suite.sh all' "$fixture/plan"
if grep -q -- '--aip-resource-loopback' "$fixture/plan"; then
  echo 'local CI must not take a suite-wide loopback lock' >&2
  exit 1
fi
grep -q $'^PLAN\tmanifest\t' "$fixture/plan"
grep -q $'^PLAN\tpreflight-push\t' "$fixture/plan"
if grep -q 'make qa\| -race' "$fixture/plan"; then exit 1; fi
if [[ $(uname -s) == Linux ]]; then
  cat > "$fixture/bin/make" <<'STUB'
#!/usr/bin/env bash
[[ $1 == dev-test-changed ]] || exit 2
[[ ${AIP_GO_SLOT_MODE:-} == hard ]] || exit 14
mkdir -- "$TMPDIR/aip-runtimebundle-cache-fixture"
touch -- "$TMPDIR/aip-runtimebundle-cache-fixture/aip_spill_fixture.tmp"
if [[ ${FAKE_TERMINATE:-} == true ]]; then
  kill -TERM "$PPID"
  exit 0
fi
printf 'fixture changed-suite failure\n'
umask
if [[ ${FAKE_ADMISSION_BLOCKED:-} == true ]]; then
  echo 'go guard: resource-blocked: no Go slot freed within 0s (AIP_GO_SLOT_MODE=hard); toolchain not started.'
  exit 2
fi
exit 13
STUB
  chmod +x "$fixture/bin/make"
  status=0
  (unset AIP_GO_SLOT_MODE; umask 022; bash "$scripts/local-ci.sh" --run "$base" "$fixture/evidence") > "$fixture/run" || status=$?
  [[ $status -eq 13 ]]
  runs=("$fixture"/evidence/run.*)
  [[ ${#runs[@]} -eq 1 && $(stat -c %a "${runs[0]}") == 700 ]]
  grep -qx "head=$(git rev-parse HEAD)" "${runs[0]}/revision.txt"
  grep -qx 'exit=13' "${runs[0]}/result.txt"
  grep -qx 'fixture changed-suite failure' "${runs[0]}/changed.log"
  grep -Eq '^0*22$' "${runs[0]}/changed.log"
  grep -q $'^FAIL\tchanged\t' "${runs[0]}/checks.tsv"
  [[ ! -e "${runs[0]}/tmp" ]]
  [[ ! -e "${runs[0]}/contracts.log" ]]
  status=0
  (unset AIP_GO_SLOT_MODE; FAKE_ADMISSION_BLOCKED=true bash "$scripts/local-ci.sh" --run "$base" "$fixture/blocked") > "$fixture/run" || status=$?
  [[ $status -eq 75 ]]
  runs=("$fixture"/blocked/run.*)
  grep -qx 'exit=75' "${runs[0]}/result.txt"
  grep -q $'^BLOCKED\tchanged\t' "${runs[0]}/checks.tsv"
  [[ ! -e "${runs[0]}/tmp" ]]
  [[ ! -e "${runs[0]}/contracts.log" ]]
  status=0
  (unset AIP_GO_SLOT_MODE; FAKE_TERMINATE=true bash "$scripts/local-ci.sh" --run "$base" "$fixture/terminated") > "$fixture/run" || status=$?
  [[ $status -eq 143 ]]
  runs=("$fixture"/terminated/run.*)
  grep -qx 'exit=143' "${runs[0]}/result.txt"
  [[ ! -e "${runs[0]}/tmp" ]]
fi
printf 'dirty\n' >> fixture.go
if bash "$scripts/local-ci.sh" --plan "$base" > "$fixture/plan"; then
  echo 'dirty source was accepted' >&2
  exit 1
fi
printf 'OK: local CI planning, root suite and resource-block reporting\n'
