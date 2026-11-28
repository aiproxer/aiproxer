# Implementation Plan

Phases follow `design.md`: tasks 1.x land as ordinary pull requests in the current repository and are reversible; task 2.x is the maintainer-run cutover; tasks 3.x land after cutover in the public and private repositories.

- [ ] 1. Prepare the split inside the current repository

- [ ] 1.1 Split the Enterprise code into its own module
  - Add the Enterprise module definition with the module path `github.com/aiproxer/aiproxer/enterprise`, requiring the open-source module through a relative replacement, following the existing nested-module pattern.
  - Tidy both modules so the root module no longer carries Enterprise-only dependencies.
  - Done when the root module builds and tests without compiling any Enterprise package, the Enterprise module builds and tests on its own, and the export workflow's extracted-tree build still passes; no Enterprise import path changes.
  - _Requirements: 2.1, 2.4_
  - _Boundary: EnterpriseModule_
  - _Validation: `go build ./... && make dev-test-changed`; `go -C enterprise test ./...`; `go run ./tools/ossexport` on the branch head_

- [ ] 1.2 Make the open-source checks independent of the Enterprise layout
  - Make the root build targets, module scripts, test-scope tables, the race partition contract and the database-parity discovery roots treat Enterprise as an optional nested module; keep the import-ban rule strings.
  - Remove Enterprise steps from the CI, QA, nightly race/fuzz, dependency-sync, auto-update and plugin release-gate workflows, or point them at the Enterprise module explicitly.
  - Done when, in a scratch copy of the branch with `enterprise/` deleted, the root `make` check targets, `make dev-test-changed`, `internal/qa` and `internal/archtest` pass.
  - _Requirements: 1.2, 2.5_
  - _Boundary: OSSDecoupling_
  - _Depends: 1.1_
  - _Validation: scratch-copy run of `make dev-test-changed` and `go test ./internal/qa/... ./internal/archtest/...` with `enterprise/` removed_

- [ ] 1.3 (P) Declare and enforce the Enterprise surface
  - Generate the initial declared list from the open-source packages Enterprise production code imports today (about 20 `internal/` and 11 `pkg/` entries).
  - Add the surface check: unlisted open-source imports in production files fail with file and package; listed entries that no production file uses fail; test files are ignored.
  - Done when the check passes on the current tree and a table test proves the permitted, unlisted and unused-entry cases.
  - _Requirements: 3.1, 3.2, 3.3_
  - _Boundary: SurfaceCheck_
  - _Depends: 1.1_
  - _Validation: `go -C enterprise test ./internal/archtest/...`_

- [ ] 1.4 (P) Extract the public guard from the export checks
  - Move the tree checks out of the export tool into a check-only command that inspects a directory and reports Enterprise paths, Enterprise imports and Enterprise-classified spec paths.
  - Make the export workflow call the guard on its export output; the export tool keeps working until retirement.
  - Done when the moved check tests pass, a new case rejects an Enterprise-classified spec path in a directory input, and the export workflow's guard step passes on the branch head.
  - _Requirements: 1.3_
  - _Boundary: PublicGuard_
  - _Validation: `go test ./tools/publicguard/... ./tools/ossexport/...`_

- [ ] 1.5 Prepare the public repository's development assets
  - Add a public Dependabot configuration without Enterprise directories that the export publishes.
  - Run the public guard in the QA workflow on the export output.
  - Confirm the public repository has the secrets its workflows use and record the required-check list for the cutover's public gate step.
  - Done when an export of the branch head contains the public Dependabot configuration and workflows that reference no Enterprise path, and the required-check list is recorded in the cutover pull request description.
  - _Requirements: 1.1, 1.2_
  - _Boundary: PublicDevAssets_
  - _Depends: 1.2, 1.4_
  - _Validation: export of the branch head, then `go run ./tools/publicguard <export dir>` and a search of its workflows for `enterprise`_

- [ ] 2. Cut over the development home

- [ ] 2.1 Freeze, export and verify
  - Record a disposition for every open private pull request that touches open-source paths: merged, re-opened in the public repository, or closed with a comment.
  - Archive the private repository, export its final `main` to the public repository, and compare the two trees; on any difference, unarchive and stop.
  - Enable branch protection on public `main` with the recorded required checks.
  - Done when public `main` equals the export of the final private `main`, the public repository keeps its name, stars, issues and history, and a public pull request cannot merge without the required checks.
  - _Requirements: 1.1, 1.4, 1.5, 5.1, 5.2, 5.3_
  - _Boundary: CutoverRunbook_
  - _Depends: 1.3, 1.5_
  - _Validation: tree comparison per the design's Cutover Procedure step 4; branch protection visible in the public repository settings_

- [ ] 2.2 Reduce the private repository to Enterprise content
  - Unarchive and push one reduction commit: remove the open-source tree, keep the Enterprise module and the Enterprise-classified specs, add the private check command, hooks with the secret scan, and the private Dependabot configuration.
  - Pin the Enterprise module to the public `main` commit verified in 2.1, with no relative replacement.
  - The commit exceeds the change-size gate and is applied by the maintainer under the `AGENTS.md` override rules.
  - Done when a fresh clone of the private repository passes `make check` and builds the Enterprise distribution, and the repository keeps its name, issues and full history.
  - _Requirements: 2.1, 4.1, 4.2, 4.3, 4.4_
  - _Boundary: PrivateRepoAssets_
  - _Depends: 2.1_
  - _Validation: fresh clone, `make check`, `go -C enterprise build ./cmd/aipstd-enterprise`_

- [ ] 3. Settle both repositories after cutover

- [ ] 3.1 (P) Retire the export flow in the public repository
  - Remove the export tool and its workflow, the `export-ignore` attributes, and rename the public Dependabot configuration into place.
  - Run the public guard on the checkout in CI and in the pre-push hook.
  - Done when a public pull request that adds an `enterprise/` path fails the guard in CI and in the pre-push hook, and no workflow or script references the export tool.
  - _Requirements: 1.3, 5.4_
  - _Boundary: Retirement_
  - _Depends: 2.1_
  - _Validation: `go run ./tools/publicguard .`; a scratch commit adding `enterprise/x.go` is refused by the pre-push hook_

- [ ] 3.2 (P) Update the public development instructions
  - Rewrite the open-core and repository sections of `AGENTS.md`, the Enterprise zone in `structure.md`, the related lines in `tech.md` and `product.md`, and `docs/development-iteration.md` for the two-repository arrangement; remove the temporary private-CI section. `VISION.md` and its digest block stay untouched.
  - Done when `kirocheck` passes and no public instruction describes the export flow or the private repository as the open-source development home.
  - _Requirements: 5.5_
  - _Boundary: Retirement_
  - _Depends: 2.1_
  - _Validation: `go run ./tools/kiro/kirocheck`; `go test ./internal/qa -run TestVisionDigest`_

- [ ] 3.3 (P) Add the pin update and private instructions
  - Add the pin update command, the cross-repository workspace example, and the private `AGENTS.md` covering Enterprise-only scope, the pin workflow, the declared surface and local evidence.
  - Done when one real pin update to the current public `main` is a single reviewable `go.mod`/`go.sum` change that passes `make check`, a failing update leaves the committed pin unchanged, and a local workspace builds against a sibling public checkout without editing the pin.
  - _Requirements: 2.2, 2.3, 2.4, 4.3, 5.5_
  - _Boundary: PrivateRepoAssets_
  - _Depends: 2.2_
  - _Validation: `make bump-oss REV=main`; `GOWORK=off make check`; workspace build with `go.work` from the example_
