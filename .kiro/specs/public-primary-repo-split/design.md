# Design Document: public-primary-repo-split

## Overview
Open-source development moves to the public repository `aiproxer/aiproxer`, where pull requests get remote CI before merge. The private repository `aiproxer/aiproxer-enterprise` keeps only the Enterprise module, which depends on one pinned public revision and may import only a declared list of open-source packages. The export publication flow is retired. Runtime behaviour of the stock and Enterprise distributions does not change.

The first consumers are the next open-source pull request after cutover and the first Enterprise pin update. Until the cutover step every change is additive and reversible inside the current repository; afterwards an open-source change that breaks Enterprise surfaces only at the next pin update, and the previous pin keeps building.

### Goals
- Enterprise builds and tests as its own module before any repository moves.
- The public repository can run every open-source check with no Enterprise content.
- A frozen, verified cutover leaves the public repository as the open-source home and the private repository as Enterprise-only.
- Done: an open-source pull request merges in the public repository on green remote checks, and the private repository passes `make check` against a pinned public revision.

### Non-Goals
- Versioned `pkg/` extension contracts replacing `internal/` imports (Deferred).
- Public advisory signal on API changes to declared-surface packages (Deferred).
- Scheduled automatic pin updates, private remote CI, Enterprise release automation (Deferred).
- Narrowing the surface or restricting Enterprise test imports (Deferred).
- Moving pre-split private history into the public repository (never).

## Boundary Commitments

### This Spec Owns
- The Enterprise module definition and its dependency on the open-source module.
- The declared Enterprise surface and its check.
- The public guard check and its use in public CI and hooks.
- The cutover procedure, the private repository reduction, and retirement of the export flow.
- Development instructions describing the two-repository arrangement.

### Out of Boundary
- Any runtime, routing, plugin, billing or SDK behaviour.
- Content of parked billing specs (moved, not edited).
- GitHub organisation billing and plan changes.

### Allowed Dependencies
- Go modules (`go.mod` `require`/`replace`, `go.work` for local development only).
- Existing `tools/ossexport` check logic, moved into the public guard.
- Existing hooks (`scripts/hooks`), `scripts/check-staged-secrets.sh`, `tools/kiro/kirocheck`, `tools/devcheck`.
- GitHub repository archiving and public-repository branch protection.

### Revalidation Triggers
- Adding an open-source package to the declared surface (reviewed change in the private repository).
- Renaming or removing an open-source package on the declared surface (breaks at the next pin update).
- Changing the module path of either module.

## Architecture

### Seams Reused
- **Nested-module pattern**: the 44 existing nested modules use `require github.com/aiproxer/aiproxer` with `replace => <relative path>`; `enterprise/go.mod` follows it before cutover (requirement 2.1).
- **Export checks**: `tools/ossexport/checks.go` already refuses Enterprise paths and imports in a tree; the public guard reuses it (requirement 1.3).
- **Public seams**: `pkg/aipruntime.BuildWithBilling` and `pkg/aipsdk/*` remain the intended attachment points; the declared surface records the `internal/` remainder.
- **Public canary**: `testdata/enterprise_module` keeps proving a separate module can build on public `pkg/` seams.
- **New seam — declared surface list**: one data file plus one check (requirement 3); no existing seam names permitted cross-repository imports.

### Project Boundary Questions (AIProxer)
- Core-owned or plugin-owned? Neither; repository layout and build wiring.
- New canonical concept? No.
- Streaming-first path preserved? Unchanged.
- Provider SDK leakage avoided? Unchanged; no runtime code moves.
- No retry/failover after first client-visible output? Unchanged.
- Secure-session, diagnostics, or startup-security posture affected? No.

### Phases and Flow
1. **Pre-cutover (current private repository, ordinary PRs)**: Enterprise module split; open-source tree free of Enterprise build paths; declared surface; public guard; public development assets. All reversible.
2. **Cutover (maintainer, one session)**: freeze, final export, verification, reduction.
3. **Post-cutover**: retirement of the export flow and instruction updates in the public repository; private development commands.

```mermaid
sequenceDiagram
    participant M as Maintainer
    participant P as Private repo
    participant X as Export
    participant G as Public repo
    M->>P: record disposition of open OSS PRs
    M->>P: archive (read-only freeze)
    M->>X: export final private main
    X->>G: push export commit
    M->>G: compare public main tree with export tree
    alt trees differ
        M->>P: unarchive, abandon (rollback)
    else trees equal
        M->>G: enable branch protection and required checks
        M->>P: unarchive, push reduction commit pinning public main
        M->>P: make check
    end
```

## File Structure Plan

### New Files (current repository, pre-cutover)
- `enterprise/go.mod`, `enterprise/go.sum` — module `github.com/aiproxer/aiproxer/enterprise`; `require github.com/aiproxer/aiproxer v0.1.0` with `replace github.com/aiproxer/aiproxer => ../`.
- `enterprise/oss-surface.txt` — declared open-source packages permitted in Enterprise production code, one path per line relative to the module root, `#` comments.
- `enterprise/internal/archtest/oss_surface_test.go` — the surface check.
- `tools/publicguard/main.go`, `tools/publicguard/checks.go`, `tools/publicguard/checks_test.go` — check-only command over a directory; logic moved from `tools/ossexport/checks.go`.

### New Files (private repository, at reduction)
- `Makefile` — `check` and `bump-oss` targets.
- `AGENTS.md` — short private instructions: Enterprise-only scope, pin workflow, local evidence, link to public instructions.
- `scripts/hooks/pre-commit`, `scripts/check-staged-secrets.sh`, `.gitleaks.toml` — copies of the public secret scan and a formatting/vet hook.
- `.github/dependabot.yml` — private Dependabot for `/enterprise`.
- `go.work.example` — documents `use ./enterprise` and `use ../aiproxer` for cross-repository work; `go.work` is ignored.

### Modified Files (current repository, pre-cutover)
- `go.mod`, `go.sum` — tidied without Enterprise-only dependencies.
- `Makefile` — billing-schema and Enterprise integration targets move to `enterprise/` or run `go -C enterprise`; no root target needs Enterprise to exist.
- `scripts/check-all-modules.sh`, `scripts/lint-all-modules.sh`, `scripts/tidy-all-modules.sh`, `scripts/ci-suite-shard.sh`, `scripts/ci-scope.sh`, `scripts/billing-convergence-certify.sh` — treat `enterprise/` as an optional nested module.
- `tools/devcheck/internal/testscope/paths.go`, `tools/devcheck/quarantine.go` — Enterprise paths optional.
- `internal/qa/race_check_partition_contract_test.go`, `internal/archtest/database_parity_discovery_roots.go`, `internal/archtest/enterprise_boundary_test.go` — pass when `enterprise/` is absent; import-ban rule strings stay.
- `.github/workflows/{ci,qa,race-fuzz-nightly,dependency-sync,auto-update-prs,backend-plugin-release-gates}.yml` — no step requires Enterprise; `qa.yml` runs `tools/publicguard` on the export output.
- `.github/workflows/oss-export.yml` — runs the guard through `tools/publicguard`.
- `.github/dependabot.public.yml` — public Dependabot configuration without Enterprise directories; exported, and renamed to `dependabot.yml` in the public repository during retirement.

### Modified or Removed Files (public repository, post-cutover)
- `.github/dependabot.yml` — replaced by the public configuration.
- `tools/ossexport/` and `.github/workflows/oss-export.yml` — removed.
- `.gitattributes` — `export-ignore` entries removed.
- `scripts/hooks/pre-push` — runs `tools/publicguard .`.
- `AGENTS.md`, `.kiro/steering/{structure,tech,product}.md`, `docs/development-iteration.md` — two-repository arrangement; the "Temporary: remote CI unavailable" section and export references removed. `VISION.md` and its digest block are not edited.

### Removed Files (private repository, at reduction)
- Everything except `enterprise/`, the Enterprise-classified `.kiro/specs/` paths (the current `export-ignore` set), and the new private files above.

## Components and Interfaces

| Component | Location | Intent | Requirements |
|-----------|----------|--------|--------------|
| EnterpriseModule | `enterprise/go.mod` | Separate module, one pinned open-source dependency | 2.1, 2.4, 4.4 |
| OSSDecoupling | root `Makefile`, `scripts/`, `tools/devcheck`, `internal/qa`, `internal/archtest`, workflows | Open-source checks run with no Enterprise content | 1.2, 2.5 |
| SurfaceCheck | `enterprise/oss-surface.txt`, `enterprise/internal/archtest/oss_surface_test.go` | Enforce declared open-source imports | 3.1, 3.2, 3.3 |
| PublicGuard | `tools/publicguard` | Refuse Enterprise paths and imports in a tree | 1.3 |
| PublicDevAssets | `.github/dependabot.public.yml`, workflows, branch protection | Remote checks gate public PRs | 1.1, 1.2 |
| CutoverRunbook | this design, "Cutover Procedure" | Freeze, export, verify, reduce, rollback | 1.4, 1.5, 4.2, 5.1, 5.2, 5.3 |
| PrivateRepoAssets | private `Makefile`, `AGENTS.md`, hooks, `go.work.example` | Enterprise-only repository with one-command checks and pin updates | 2.2, 2.3, 4.1, 4.3 |
| Retirement | public `tools/ossexport` removal, instructions | Export flow retired, instructions current | 5.4, 5.5 |

#### SurfaceCheck
- Parses every non-`_test.go` file under `enterprise/` with `go/parser` (imports only).
- An import is open-source when it has the prefix `github.com/aiproxer/aiproxer/` and not `github.com/aiproxer/aiproxer/enterprise`.
- Fails listing `file: import` for each open-source import whose package path (relative to the module root, for example `internal/core/config`) is not in `oss-surface.txt`; also fails on list entries that no production file uses, so the list cannot drift.
- The initial list is generated once from current imports (20 `internal/`, 11 `pkg/` entries); additions are reviewed edits.

#### PublicGuard
```text
go run ./tools/publicguard [-module github.com/aiproxer/aiproxer] DIR
```
- Fails with exit status 1 and one line per violation when DIR contains a path with an `enterprise` segment, a Go import of `github.com/aiproxer/aiproxer/enterprise/...`, or a path under the Enterprise-classified spec set (the directory list moved from `.gitattributes`).
- Exit status 0 and no output when clean.

#### Private `Makefile`
- `make check` — with `GOWORK=off`: `gofmt -l` (fails on output), `go vet ./...`, `go test ./...` (includes SurfaceCheck), secret scan of the working tree; in `enterprise/`.
- `make bump-oss REV=<commit|main>` — `go get github.com/aiproxer/aiproxer@REV`, `go mod tidy`, then `make check`; the resulting `go.mod`/`go.sum` diff is the reviewable pin update.

## Cutover Procedure
Preconditions: pre-cutover tasks merged; `make dev-test-changed` and the export workflow's checks pass on private `main`.
1. **Dispositions (5.1)**: list open private PRs; each touching open-source paths is merged, re-opened against the public repository, or closed with a comment.
2. **Freeze (5.2)**: archive the private repository.
3. **Final export (1.5)**: run the export for private `main` and push it to public `main` as an ordinary export commit.
4. **Verify (1.4, 1.5)**: compare the tree of public `main` with the export output (`git diff --quiet` between the two trees). Public name, issues and history are untouched by construction. If they differ, unarchive and stop: the previous arrangement is intact (5.3).
5. **Public gate (1.1)**: enable branch protection on public `main` with the CI and QA workflows as required checks.
6. **Reduce (4.1, 4.2)**: unarchive; push one commit that removes the open-source tree, keeps the Enterprise content and adds the private assets, with `enterprise/go.mod` pinning the public `main` commit from step 3 and no `replace`. This commit exceeds the change-size gate and is applied by the maintainer under `AGENTS.md` overrides. History and issues stay.
7. **Confirm (4.3, 4.4)**: `make check` and `go -C enterprise build ./cmd/aipstd-enterprise` pass in a fresh clone.
- **Rollback after step 6**: `git revert` of the reduction commit restores the previous tree; nothing was rewritten.

## Error Handling
- SurfaceCheck and PublicGuard fail closed with named paths; they never rewrite files.
- `make bump-oss` leaves `go.mod` unchanged if `go get` fails; a failing `make check` leaves the change uncommitted for the maintainer to fix or drop.
- A developer `go.work` cannot hide a pin problem because `make check` sets `GOWORK=off`.

## Testing Strategy
- SurfaceCheck: table test over a temporary module tree — permitted import passes, unlisted `internal/` import fails naming file and package, unused list entry fails, `_test.go` imports ignored.
- PublicGuard: the existing `tools/ossexport` check tests move with the logic; add one case for a directory input with an Enterprise-classified spec path.
- Module split: `go build ./... && go test ./...` at the root and `go -C enterprise test ./...` pass; the export workflow's extracted-tree build still passes.
- Cutover: steps 4 and 7 are the verification; no new test infrastructure.
- Existing generic rules: `internal/archtest` import ban for `enterprise` stays unchanged.
