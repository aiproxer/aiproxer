# Release gates

What a published AIProxer release has verified, and what an operator can check
locally before trusting a build.

This page describes the release contract for the open-source distribution. It
does not describe the vendor's internal delivery process.

## OSS release candidate checklist

Verify real-client interoperability before releasing the OSS export. A release is cut only when all of the following hold.

- [ ] **Real-client interoperability.** Every supported client family
      (OpenAI Responses and Chat Completions, Anthropic Messages, Google
      Gemini, OpenResponses) completes a representative streaming turn,
      including a tool call, against a supported backend.
- [ ] **Session continuity.** An interrupted response resumes, or fails with an
      explicit error, and never silently restarts mid-output.
- [ ] **Protocol parity.** Every translation matrix row is either implemented
      with automated evidence or declared out of scope in the protocol matrix.
- [ ] **Database parity.** SQLite and PostgreSQL produce the same persisted
      behaviour for the components that support both.
- [ ] **Race and fuzz evidence.** The bounded race and fuzz lanes pass on Linux.
- [ ] **Migration fixtures.** Exactly three golden JSON fixtures under
      `testdata/migration/` with fixed names, enforced by
      `TestMigrationGoldenFixtureInventory`.
- [ ] **Dependency and vulnerability scan.** No unreviewed module change and no
      known vulnerability with a published advisory and an available fix.

## Verifying a build locally

Every check below runs from the repository root and needs only a Go toolchain, except the OpenResponses compliance row, which runs in the private release lane.

| Gate | Criterion | Command |
| --- | --- | --- |
| Build | The `aipstd` binary builds | `make build` |
| Vet | Standard static analysis is clean for the root module | `make vet` |
| Formatting | No source file would be rewritten, in the root or any shipped module | `make fmt` |
| Unit and integration tests | The root suite and every shipped connector/support module pass | `make test` |
| Race | The suite passes under the race detector on Linux | `make test-race` |
| Protocol conformance | The conformance matrix passes | `go test ./internal/testkit/conformance/...` |
| OpenResponses compliance | The pinned official OpenResponses compliance suite passes against the full deployment | the private test-openresponses-compliance target (not shipped in this distribution) |
| Database parity | SQLite and PostgreSQL-direct parity contracts pass | `go test ./internal/testkit/dbparity/...` |
| Cross-platform binaries | All six release targets cross-compile | `make package` |
| Optional connectors | The packed connector trees install and answer a smoke request | `make package-full`, `make package-plugin-smoke` |
| Release cleanliness | Every tracked file is an intended source, documentation, or fixture file | review `git ls-files` against `.release-files` |

`make build` and `make vet` are rooted at the root module, as the published CLI
and SDK are. `make test` discovers and runs every nested module under `api/`,
`pkg/`, `connectors/`, and `connector-support/`, and `make fmt` checks all of
those source trees, so a change to an optional connector is covered by the same
gates as the root. `make package-full` builds the optional connector bundles;
`make package-minimal` stages the standard set only.

The `config/examples/` tree is itself a gate: every sample configuration is
parsed by the route inspector in CI, so an example that cannot load fails the
release.

## Known limitations in the alpha

These are documented, accepted limitations rather than defects:

- **Windows race evidence is unsupported.** The Go race detector is not
  available for this workload on Windows; Linux CI owns race coverage. A
  Windows build is otherwise supported.
- **Capacity claims are measured per profile.** A sampled-workload run does not
  certify a fixed stream-count tier. Do not publish a capacity number that a
  recorded run did not produce.
- **Alpha configuration stability.** Configuration keys can change between
  releases. `aipstd check-config` is the authority for a given build.

## What a release does not promise

- Exact wire fidelity for semantics a backend cannot represent. The default is
  an explicit, logged, operator-configurable degradation, not a refusal; see
  [`operations-limits.md`](operations-limits.md).
- Transparent retry after the first downstream content event. There is none, by
  design.
- Any behaviour of the closed-source commercial add-on. This repository
  documents the open-source core only.