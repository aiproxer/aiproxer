# Requirements Document: Branch-Local Compaction State

## Introduction

Operators using compaction continuity pay for every retained branch when the feature persists a change to one branch. In the #2045 serial baseline at `620d57440333b8f9e731785235bf1cf742cdfd89`, increasing unrelated branches from 1 to 1,023 raised the snapshot from 4,804 to 4,483,035 bytes per mutation. This slice makes persistence branch-local while preserving same-store reconstruction and failure atomicity. It is a focused companion to [High-Concurrency Performance Hardening](../high-concurrency-performance-hardening/requirements.md), not a capacity or concurrent-progress claim.

## V1 Slice

- **Delivers:** Branch-local persistence and one validated, atomic import from an existing v1 snapshot on controlled sequential reconstruction.
- **First consumer:** The stock process-owned compaction continuity feature.
- **Safe degradation:** No partial activation. Before publication, a failed import leaves v1 authoritative subject to its original expiry; after publication, an unreadable v2 is reported, not replaced with stale or empty state.

## Deferred

- Live deployment upgrade, same-store downgrade, concurrent or mixed-version writers, cross-process recovery, new storage backends or generic storage API changes — follow-up only if requested.
- Throughput tuning and broader concurrency changes — follow-up only on measured evidence.
- Preview/open source-work reuse (#2060), extractor or job-scheduler policy, and SDK changes — outside this slice.

## Boundary Context

- **In scope:** Exclusive sequential reconstruction over the exact retained stock process store, its shared clock, and the same job authority; bounded import, reopen and steady-state writes.
- **Adjacent expectations:** The reconstructing caller stops and drains old mutators before handing over ownership. The retained scheduler and its result expiry continue unchanged. A new process starts fresh; a generation reload borrows the existing process state. No new deployment operation is introduced.
- **Boundary ownership:** Compaction continuity feature and its internal process-host binding. No route, public contract, auxiliary request payload or release-boundary change.

## Requirements

### Requirement 1: Atomic authority transfer
**Objective:** As an operator, I want an interrupted import to leave one authoritative format, so that a restart of the controlled reconstruction never serves partial or stale state.

#### Acceptance Criteria
1. When the feature exclusively reopens a supported store containing v1, the feature shall validate the complete eligible branch set before publishing one authoritative v2 state.
2. If import fails or is interrupted before publication, the feature shall leave the v1 state and its remaining lifetime unchanged, expose no staged v2 branch, and use the then-current v1 state on a new import attempt.
3. When publication succeeds, the feature shall reopen only v2 even if construction was interrupted immediately afterward, and an old reader shall reject that store rather than activate an empty registry.
4. If the authoritative state is unreadable, unsupported, or incompatible with the applicable bounds, the feature shall report the failure without partial activation or fallback to an older format.

### Requirement 2: Reconstruction and expiry
**Objective:** As a user of compaction continuity, I want reconstruction to preserve my branch and valid pending work without giving expired or retired work authority over a successor.

#### Acceptance Criteria
1. When reconstruction retains the same store, clock and job authority, the feature shall preserve each live branch's scope, source and capsule content, watermarks, revision, committed transaction, and pending job, preview and injection state.
2. When that branch is first captured again in the correct trusted scope, the feature shall let the same valid retained job merge without resubmitting it, subject to existing job expiry, identity and revision checks.
3. When a branch expires, is retired or is recaptured, the feature shall reject operations bound to the old incarnation even if the stable binding and revision are reused.
4. While persisted state is read, validated or reopened, the feature shall not refresh expiry; a branch at or past its deadline shall not be served or counted as live.
5. If a supported bound is reduced on reopen and the live state cannot fit, the feature shall reject the change without truncation, hidden eviction or partial activation.

### Requirement 3: Branch-local writes and ownership
**Objective:** As an operator with many retained branches, I want a change to one branch to persist only that branch, so that unrelated state does not increase the payload written.

#### Acceptance Criteria
1. When one branch is mutated in steady state, the feature shall serialize and write only that branch, without reserializing or writing peer payloads or rewriting a global snapshot; retirement shall affect only the target.
2. If the backing write is rejected, the feature shall expose the prior authoritative state both live and on subsequent reopen; when the write succeeds, the committed state shall be available on same-store reopen subject to expiry.
3. When a process starts fresh or compiles, publishes or rejects a reload candidate, the host shall neither import state from a previous process nor transfer ownership of the existing process coordinator to a generation.
4. While persistence for one branch is blocked, the feature shall allow independent operations on another branch to progress without waiting for the first branch's write.
