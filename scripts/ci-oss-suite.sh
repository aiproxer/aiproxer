#!/usr/bin/env bash
set -euo pipefail
shard=${1:?usage: ci-oss-suite.sh all|heavy|rest|rest-2 EXPORT_DIR}
script_dir=$(cd "$(dirname "$0")" && pwd)
cd "${2:?missing export directory}"
# Every package of the exported tree runs. Only the individual tests
# that need the private repository state are skipped, and each one is
# named with the reason it cannot run in a published checkout:
#   git archive of a recorded commit, git rev-parse HEAD, git diff,
#   or git status
#     TestConversationViewChangedGoFileCountUnderGate
#     TestLoadGitCommitFSContext_CancellationAndCacheRecovery
#     TestLoadGitCommitFSContext_CancelledLoadDoesNotPoisonCache
#     TestResidualOwnershipInventoryContract_Live
#     TestResidualOwnershipInventoryContract_ValidatesSHAIdentity
#     TestRootHygiene_DirtyGoFiles
#     TestRun_BaseFlagUsesSelectedRevision
#     TestShrinkage_APIKeyCredentialBaselinesArePinnedAndDisjoint
#     TestShrinkage_OpenCoreAdminBaselinesArePinnedAndDisjoint
#     TestShrinkage_OpenCoreSeamBaselinesArePinnedAndDisjoint
#     TestShrinkage_OpenCoreServeBaselinesArePinnedAndDisjoint
#     TestShrinkage_SourceOwnershipBaselinesArePinnedAndDisjoint
#   a Kiro specification, its budget ceilings, its export omissions
#   (git check-attr needs the repository worktree), or its evidence
#   table
#     TestExportOmissions_Repository
#     TestGrandfatheredCeilingsMatchRepository
#     TestKiroSpec
#     TestPhase1ProducerConsumerCensusIsExactAndDispositioned
# The source-boundary rules of the architecture package and the
# repository-policy checks of the quality package keep running: the
# export tool covers the Enterprise import boundary, not the other
# architecture rules.
skip='TestConversationViewChangedGoFileCountUnderGate|TestLoadGitCommitFSContext_CancellationAndCacheRecovery|TestLoadGitCommitFSContext_CancelledLoadDoesNotPoisonCache|TestResidualOwnershipInventoryContract_Live|TestResidualOwnershipInventoryContract_ValidatesSHAIdentity|TestRootHygiene_DirtyGoFiles|TestRun_BaseFlagUsesSelectedRevision|TestShrinkage_APIKeyCredentialBaselinesArePinnedAndDisjoint|TestShrinkage_OpenCoreAdminBaselinesArePinnedAndDisjoint|TestShrinkage_OpenCoreSeamBaselinesArePinnedAndDisjoint|TestShrinkage_OpenCoreServeBaselinesArePinnedAndDisjoint|TestShrinkage_SourceOwnershipBaselinesArePinnedAndDisjoint|TestExportOmissions_Repository|TestGrandfatheredCeilingsMatchRepository|TestKiroSpec|TestPhase1ProducerConsumerCensusIsExactAndDispositioned'
bash scripts/check-crash-safety.sh
listed=$(go list ./...)
if [[ $shard != all ]]; then
  listed=$(printf '%s\n' "$listed" | bash "$script_dir/ci-suite-shard.sh" "$shard")
fi
[[ -n $listed ]] || { echo "OSS suite: no packages for $shard" >&2; exit 1; }
mapfile -t packages <<< "$listed"
go test -ldflags=-w -timeout=25m -skip "^(${skip})\$" "${packages[@]}"
