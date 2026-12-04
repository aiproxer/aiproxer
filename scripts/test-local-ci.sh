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
env) ;;
build) [[ $3 == /dev/null ]] ;;
run)
  if [[ $2 == ./tools/ossexport ]]; then
    [[ $5 == -out && $7 == -extract-dir ]] || exit 3
    touch "$6"
    mkdir -p "$8"
  fi
  ;;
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
if [[ ${FAKE_LATE_RUN:-} == true ]]; then
  case $1 in
    dev-test-changed) [[ " $* " == *' DEV_OUTPUT=summary '* ]] || exit 16 ;;
    verify-product)
      output=${2#PRODUCT_SMOKE_EVIDENCE=}
      mkdir -p "$output"
      echo 'fixture product summary' > "$output/summary.json"
      ;;
  esac
  exit 0
fi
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

  for script in test-local-ci check-local-specifics check-release-clean test-ci-manifest-refs test-quality-checks test-quality-gate-fast-owner-skip test-check-local-specifics worktree-create test-prepush-base worktree-push pr-status check-crash-safety ci-root-suite lint-all-modules ci-openresponses-coverage; do
    printf '#!/usr/bin/env bash\nexit 0\n' > "scripts/$script.sh"
  done
  cat > scripts/ci-oss-suite.sh <<'STUB'
#!/usr/bin/env bash
[[ -d $2 ]] || exit 17
echo 'fixture export suite'
exit "${FAKE_EXPORT_EXIT:-0}"
STUB
  mkdir -p .github
  : > .github/test-quarantine.txt
  git add scripts .github/test-quarantine.txt
  git -c user.name=Test -c user.email=test@example.org commit -qm lanes
  for verdict in 0 19; do
    status=0
    FAKE_LATE_RUN=true FAKE_EXPORT_EXIT=$verdict bash "$scripts/local-ci.sh" --run "$base" "$fixture/late-$verdict" > "$fixture/run" || status=$?
    runs=("$fixture"/late-"$verdict"/run.*)
    run=${runs[0]}
    if [[ $status != "$verdict" ]]; then
      cat "$run/checks.tsv" >&2
      tail -n 5 "$(awk -F 'log=' '/^(FAIL|BLOCKED)/ {print $NF}' "$run/checks.tsv")" >&2
      exit 1
    fi
    grep -qx "exit=$verdict" "$run/result.txt"
    grep -qx 'fixture export suite' "$run/oss-suite.log"
    grep -qx 'fixture product summary' "$run/product/summary.json"
    [[ ! -e $run/tmp && ! -e $run/aipstd && ! -e $run/aiproxer.tar && ! -e $run/oss-export ]]
  done
fi
printf 'dirty\n' >> fixture.go
if bash "$scripts/local-ci.sh" --plan "$base" > "$fixture/plan"; then
  echo 'dirty source was accepted' >&2
  exit 1
fi
printf 'OK: local CI planning, root suite and resource-block reporting\n'
