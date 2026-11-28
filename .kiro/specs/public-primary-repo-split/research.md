# Research Log: public-primary-repo-split

## Summary
- **Scope**: repository layout, module wiring, CI and instructions for moving open-source development to the public repository and reducing the private repository to Enterprise code.
- **Discovery type**: light (extension of the existing repository; no external services beyond GitHub and the Go module system).
- **Key findings**:
  1. A module whose path is under `github.com/aiproxer/aiproxer` may import that module's `internal/` packages from a different repository; any other module path is rejected. Verified with Go 1.26 in a scratch experiment.
  2. Enterprise production code imports 20 open-source `internal/` packages and 11 `pkg/` packages; test code adds 38 more `internal/` packages. The open-source tree has no real import of Enterprise code (only archtest rule strings and fixtures).
  3. The repository already has 44 nested modules that `require github.com/aiproxer/aiproxer` and `replace` it with a relative path, and `tools/ossexport` already looks for `enterprise/go.mod`. Splitting Enterprise into a nested module keeps every import path unchanged.

## Research Log

### Cross-module `internal/` access
- **Source**: scratch experiment (`module github.com/aiproxer/aiproxer/enterprise` requiring the public module through `replace`).
- **Finding**: build succeeds; the same code under `module example.com/other` fails with "use of internal package … not allowed". The rule is path-based, as used by `golang.org/x/tools/gopls`.
- **Implication**: the private repository needs no copy of the open-source tree; it pins a public revision.

### Current Enterprise coupling
- **Production imports (20 internal)**: `infra/db`, `core/usagelimit`, `core/config`, `core/billingport`, `core/metering` (+`aggregate`, `replay`), `infra/metering/journalstore`, `core/runtime`, `core/usageevidence`, `bunmigrate`, `jsonbody`, `testkit/dbparity`, `testkit/backendplugin`, `standardplugins`, `infra/runtimebundle`, `core/routing`, `core/controlplane`, `core/configreload`, `core/authorityattribution`.
- **Public seams already used**: `pkg/aipruntime` (`BuildWithBilling`), `pkg/aipsdk/{billing,metering,economics,controlplane,scope,policydecision,feature,authority,backendplugin}`, `pkg/aipapi`.
- **Existing public canary**: `testdata/enterprise_module` compiles a separate module against public `pkg/` seams only.
- **Implication**: the steering intent ("Enterprise attaches through the public seams", `structure.md` zone 8) is partly met; the remainder is a bounded, nameable list.

### Private content outside `enterprise/`
- **Source**: `.gitattributes` (73 `export-ignore` entries).
- **Finding**: Enterprise-classified specs (whole directories and individual files under `.kiro/specs/`) and `.github/dependabot.yml` are excluded from the export.
- **Implication**: the private repository keeps these files; the public repository needs its own Dependabot configuration.

### Open-source references to Enterprise layout
- 37 non-Enterprise Go files mention `enterprise/` (30 tests, 25 comment lines, no real imports); 6 workflows, 8 Makefile lines and several scripts and `tools/devcheck` path tables name Enterprise paths.
- **Implication**: these must stop being build or test dependencies of the open-source tree; rule strings that only forbid imports may stay.

### GitHub plan constraints
- Free-plan private repositories have no branch protection or rulesets; archiving makes a repository read-only and is reversible.
- Public repositories get free Actions minutes and branch protection.
- **Implication**: the cutover freeze uses archiving of the private repository; required checks are enforced only on the public repository.

## Design Decisions

### Boundary API: declared surface, not a new public layer
- **Options**: (a) no boundary, rely on module-path access; (b) declared, enforced list of permitted open-source packages; (c) promote the surface to versioned `pkg/` contracts now.
- **Decision**: (b). It makes the coupling explicit and reviewable with one data file and one check. (c) is deferred: it would freeze billing-adjacent internals as public contracts while billing work is parked, against "keep public contracts minimal". (a) leaves the coupling invisible.
- **Generalization kept at the interface level**: the list format distinguishes `pkg/` from `internal/` entries, so a later promotion can shrink the `internal/` part without changing the check.

### Reuse the export checks as the public guard
- **Decision**: move the tree checks of `tools/ossexport` into a check-only command that inspects a directory. Before cutover it runs on the export output; after cutover public CI runs it on the checkout. Export generation is then deleted.
- **Rejected**: writing a new scanner (duplicates tested logic).

### Keep the private module at `enterprise/`
- **Decision**: the private repository keeps the module directory `enterprise/` instead of moving it to the root, so no Enterprise file is renamed and history follows unchanged paths.

### Pin by pseudo-version
- The public repository has no version tags; the pin is a pseudo-version of a public `main` commit. Tagged releases are not required.

## Risks and Mitigations
- **Open-source change breaks Enterprise at the next pin update** — mitigation: the update is one reviewable change, and the previous pin keeps building (requirement 2.3).
- **Enterprise content pushed to the public repository** — mitigation: public guard in CI and in the pre-push hook; secret scanning stays in both repositories.
- **Cutover deletion exceeds the 100-Go-file change-size gate** — mitigation: the private reduction commit is a maintainer-applied override, as `AGENTS.md` reserves.
- **Work lost during cutover** — mitigation: freeze by archiving, tree comparison before reduction, and a reduction that a single revert restores.
