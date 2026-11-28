# Requirements Document

## Project Description (Input)
Make the public `aiproxer/aiproxer` repository the primary development repository for all open-source work (free GitHub Actions CI, keeps its stars), and shrink the private `aiproxer/aiproxer-enterprise` repository to a single Enterprise-only Go module `github.com/aiproxer/aiproxer/enterprise` that pins a public commit and imports its packages (verified: a module under that path may import the public module's `internal/` packages). Retire the `tools/ossexport` publication flow. Decide whether a deliberate Enterprise boundary API is needed instead of ad-hoc `internal/` imports.

## Introduction
All work currently happens in the private repository, whose remote CI cannot run, and the open-source tree reaches the public repository only through a periodic export. About 88% of the code is open source and could get free remote CI before merge in the public repository. This spec moves open-source development to the public repository, reduces the private repository to the Enterprise code that depends on a pinned public revision, and makes the Enterprise dependency surface explicit. Runtime behaviour of both distributions is unchanged.

## V1 Slice
- **Delivers**: Open-source pull requests run remote CI before merge in the public repository; the private repository holds only Enterprise content, which depends on one pinned public revision through a declared package surface.
- **First consumer**: The next open-source pull request after cutover (for example the release-gate work under the public release tracker) and the first Enterprise pin update.
- **Safe degradation**: Until the cutover step, every change is additive and reversible inside the current repository. After cutover, an open-source change that breaks Enterprise surfaces only when the pin is updated; the previous pin keeps building.

## Deferred
- Promote the declared surface into versioned public `pkg/` extension contracts, replacing direct `internal/` imports — follow-up: TBD (when pin updates show recurring breakage)
- Public-side advisory signal when a pull request changes the exported API of a package on the declared surface — follow-up: TBD
- Scheduled automatic pin-update pull requests in the private repository — follow-up: TBD
- Enabling remote CI in the private repository (needs a measured Enterprise-only minute budget against the plan's allowance) — follow-up: TBD
- Release automation for the Enterprise distribution from the private repository — follow-up: TBD
- Narrowing the declared surface by moving Enterprise production code off `internal/` packages — follow-up: TBD
- Restricting which open-source packages Enterprise test code may import — follow-up: TBD

## Boundary Context
- **In scope**: where open-source and Enterprise development happen, how Enterprise depends on open source, the declared Enterprise surface, the one-time cutover, retirement of the export flow, and the development instructions that describe the arrangement.
- **Out of scope**: runtime behaviour of the stock and Enterprise distributions; moving pre-split private history into the public repository; parked billing work.
- **Adjacent expectations**: the open-source tree keeps never importing Enterprise code; existing local hooks and secret scanning stay enabled in both repositories.
- **Boundary ownership**: repository layout, build wiring, CI configuration and docs; no core or plugin behaviour changes.

## Requirements

### Requirement 1: Public repository is the open-source development home
**Objective:** As a maintainer, I want open-source changes developed and checked in the public repository, so that they get remote CI before merge.

#### Acceptance Criteria
1. When a pull request proposes an open-source change in the public repository, the public repository shall run its remote checks on that pull request before it can merge.
2. When a pull request changes only open-source content, the public repository's checks shall complete without access to the private repository or to Enterprise content.
3. If a change to the public repository adds Enterprise content (the Enterprise tree or Enterprise-classified specs and prose), then the public repository's checks shall fail and name each offending path.
4. The cutover shall keep the public repository's name, stars, issues and published history.
5. When the cutover completes, the public repository's default branch shall contain the open-source tree of the private repository's final pre-cutover main revision, with no open-source change lost or reverted.

### Requirement 2: Enterprise depends on one pinned open-source revision
**Objective:** As a maintainer, I want Enterprise code built as its own unit against a pinned public revision, so that open-source development cannot silently break it.

#### Acceptance Criteria
1. The Enterprise code shall build and pass its checks as a separate unit whose only dependency on open-source code is one pinned public revision.
2. When the maintainer updates the pinned revision, the private repository shall present the update as one reviewable change and run the Enterprise checks against the new revision.
3. If an open-source change breaks the Enterprise build or checks, then the break shall surface at the pin update while the previous pin keeps building.
4. Where a maintainer develops a change spanning both repositories, the Enterprise code shall build against a local open-source checkout without editing the committed pin.
5. The open-source tree shall build, pass its checks and run its stock distribution with no Enterprise content present.

### Requirement 3: Declared Enterprise surface
**Objective:** As a maintainer, I want the open-source packages Enterprise production code may use declared explicitly, so that the coupling is visible and grows only by decision.

#### Acceptance Criteria
1. The private repository shall declare the list of open-source packages that Enterprise production code may import.
2. If Enterprise production code imports an open-source package outside the declared list, then the Enterprise checks shall fail and name the package and the importing file.
3. The declared list shall start as the open-source packages Enterprise production code imports at cutover, and each addition shall be a separate reviewed change.

### Requirement 4: Private repository holds only Enterprise content
**Objective:** As a maintainer, I want the private repository reduced to Enterprise content, so that private checks are small and nothing open source is maintained twice.

#### Acceptance Criteria
1. When the cutover completes, the private repository shall contain the Enterprise code, the Enterprise-classified specs and prose, and its own development instructions, and no copy of the open-source tree.
2. The cutover shall keep the private repository's name, issues and full prior history.
3. While remote CI is unavailable in the private repository, the maintainer shall be able to run all Enterprise checks locally with one documented command.
4. The private repository shall build the Enterprise distribution from the pinned open-source revision.

### Requirement 5: One-time cutover and export retirement
**Objective:** As a maintainer, I want a controlled, reversible cutover, so that no work is lost while the development home moves.

#### Acceptance Criteria
1. The cutover shall start only when every open private pull request that changes open-source content is merged, moved to the public repository, or closed with a recorded disposition.
2. While the cutover is in progress, the private repository shall not accept merges of open-source changes.
3. If the cutover is abandoned before completion, the maintainer shall be able to restore the previous arrangement with no lost commits.
4. When the cutover completes, the export publication flow shall be retired and the private repository shall no longer accept open-source changes.
5. When the cutover completes, the development instructions in both repositories shall describe the new arrangement, and the instructions for working around unavailable private remote CI for open-source work shall be removed.
