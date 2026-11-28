# Branch-Local Compaction State

Source and alternatives: [research.md](research.md).

## Overview

Replace the stock process compaction coordinator's v1 whole-registry writes with single-branch records. The first consumer is the existing process-owned feature. Exclusive reconstruction of that feature over the same retained stock store is the only transfer path. Refusal does not activate an empty or partial registry or revisit a published older format.

### Goals

- A single selector replacement commits a validated v1 import. Every subsequent branch mutation commits one target record, keeping unrelated eligible branches independently operable while a target write is stalled.
- Keep branch bytes and authority, deadlines, revision, pending work and release semantics across controlled sequential reconstruction; reject stale authority even after the same stable binding and revision recur.

### Non-Goals

Live upgrade, mixed writers, same-store downgrade, cross-process durability, new backend/storage SDK, extractor/scheduler/route/accounting changes, preview/Open work reuse, wire history changes, throughput tuning and capacity certification.

## Boundary Commitments

- **Owns:** Compaction persistence format/validation, branch ownership, bound reservations, and private continuation handles; the existing standard-feature process binding forwards the shared clock and constructs the coordinator/port. No new owner or lifecycle service.
- **Outside:** Caller quiescence, process-store lifetime, generation rollout, job lifetime and actual response release continue in their current owners. No parallel import, background migrator, scheduler replacement, operator operation, or plain-`Store` portability claim.
- **Allowed dependencies:** Feature uses `pkg/aipsdk/state.Store` plus its own state/codec and existing job/compaction ports. The process host binds one exact selector-read function from the same stock `corestate.NewMem`. The feature declares that narrow construction dependency without importing the core store. No SDK modifications. Holding only an arbitrary `Store` does not prove stock-store behavior.
- **Revalidate:** Store atomic/failure/clock behavior; v1 record identity or reader version handling; callback metadata and trusted scope; process-vs-generation wiring; job expiry/consumption and response-release ordering.

## Architecture

### Seams Reused

`featurehost.NewProcess` uses the same process store, logical clock and borrowed `BackgroundScheduler`; generations retain the same parent port. Reconstruction reuses the existing coordinator/port construction pair with caller-proven stopped admission and joined old mutations. It does not re-run the whole feature-host constructor against production collaborators that register observers and collectors, and feature-host close is not a quiescence barrier. A fresh process or generation compile/publish/reject cannot start an import on old state. On successful switch discard the old pair; on prepublication failure the drained v1 owner may resume. The old scheduler is neither closed nor recreated.

Compaction owns feature data, not routing, canonical state, provider transport or core release decisions. The existing preserver stages remain streaming-first; no post-content retry/failover. Diagnostics identify stage and error class, not branch keys, capsule bytes, source, or job output.

```mermaid
flowchart TD
    Drain[Stop and drain old feature calls] --> Read[Read stock selector]
    Read --> Legacy[Validate v1 and fill inactive slots]
    Legacy --> Verify[Read back all staged slots]
    Verify --> Commit[Replace selector once]
    Commit --> Open[Expose validated v2 coordinator]
    Read --> V2[Validate selected v2 only]
    V2 --> Open
```

| Resource | Owner | Withdrawal order |
|---|---|---|
| Process extension store / job registry | Existing process root / auxiliary scheduler | Remain alive across constructor handoff; normal full shutdown unchanged. |
| Coordinator + parent port | Existing feature host | Drain callers before exclusive handoff; resume old only on refused switch; discard old on committed switch. |
| Preserver / prepared turn marker | Existing generation / turn | Borrow port; stop use before coordinator handoff. Markers are ephemeral; no synthetic release or replay of the retired turn. |

## File Structure Plan

Paths below the feature root are relative to `internal/plugins/features/compactioncontinuity/`.

- `state/branch_storage.go` (new): private selector and fixed-slot codec, v1 eligibility/stage/readback/commit and v2 open. `state/branch_coordinator_state.go`, `state/branch_coordinator_types.go`: bounded directory, target capture/retire and incarnation checks, no global snapshot writer.
- `state/branch_coordinator_{capsule,jobs,preview,injection}.go`: use the same target transaction seam for all existing state-changing paths and guarded snapshots. Tests grow alongside the owning state paths.
- `internal/core/state/mem.go`: narrow existing stock entry lookup to expose the exact backing deadline together with the immutable value captured under the same lock. Build on #2048's extraction if landed; do not reintroduce decode under the shared lock.
- `internal/standardplugins/featurehost/{inputs,process}.go` and `internal/infra/runtimebundle/process_services.go`: forward the existing process clock and exact selector read, and make the existing compaction construction pair independently exercisable; generation binder unchanged. `internal/standardplugins/featurehost/compaction/{parent_port,result_adapter}.go`: captured authority and validation; no stable-key-only mutation bypass in the secondary adapter.
- `plugin.go`, `plugin_preview.go`, `plugin_response.go`, `plugin_markers.go`, `boundary_types.go`: preserve captured authority across existing callback correlation; release looks up the previously prepared handle. Reuse `plugin_helpers.go` result adapter where it already retains the capture. No change to `resultmerge` disposition, scheduler, SDK, or core callback stage.

## Components and Interfaces

| Component | Package | Contract | Acceptance IDs |
|---|---|---|---|
| Exact selector read | Stock store and process binding | Capture selector value and absolute backing deadline in one non-refreshing lookup from the same process store, with stock expiry-at-equality | 1.1, 1.2, 2.1, 2.4 |
| Selector + slot codec | Feature `state` | Validate complete selected format; stage, read back and linearize authority exactly once | 1.1, 1.2, 1.3, 1.4, 2.1, 2.4, 2.5 |
| Branch coordinator | Feature `state` | In-memory directory, target gate, precommit reservations, immutable committed target; expiry and incarnation checks | 2.1, 2.3, 2.4, 2.5, 3.1, 3.2, 3.4 |
| Host parent port + existing preserver | `featurehost/compaction` + feature | Trust-derived capture; carry captured token through merge and release. Construct once at existing owner; generation borrows. | 2.1, 2.2, 2.3, 3.3 |

### Data model and format switch

- Keep the v1 global namespace/key as the format selector. A successful nonexpiring `version: 2` value is authoritative and rejected by the actual v1 reader (`version != 1`). Do not delete that key or publish v2 by a side marker only. V2 has a private fixed slot layout, up to the existing 1,024 maximum; layout capacity is not the configurable live bound. Each mandatory numbered key holds one branch record or an explicit empty record. One bounded fill is startup/import cost, not steady-state work. No mutable persisted directory; stock Store cannot enumerate. No SQL or dbparity surface.
- A branch record stores normalized key/binding, opaque exact source/capsule bytes and digest, revisions/watermarks, committed transaction, pending job/binding/revision, pending preview/injection and last released injection, absolute original `ExpiresAt`, and incarnation. Preserve byte content; do not run extractor planning, inject into a request, or normalize old payloads to migrate. Ephemeral turn-marker proof is not persisted. Empty slots are mandatory so a missing v2 slot is corruption, not a silent missing branch.
- Validate selector, framing, hard layout limit, identity and duplicate bindings. Apply applicable live source/capsule, branch and intent limits after expiry filtering. Reject unsupported or corrupt eligible state, including zero legacy deadlines, without hidden eviction. Read back the actual staged records, validate identity/bytes/completeness, and resample live bounds/expiry at the admission check; rows crossing equality cannot be served even if present in an inactive or committed slot. Do not publish a staged slot via a live registry. No public operations until the complete selected registry is valid.
- On retry before publication, read the then-current v1, overwrite every staged slot including unused ones, and validate afresh. A rejected write, failed readback or canceled precommit leaves the old selector and backing TTL untouched. If the one selector `Put` succeeds, no cleanup or late cancellation rolls it back; construction may be interrupted and the next opener reads v2 only. A malformed v2 selector or missing/invalid required row refuses activation, never using leftover v1 content or staged empty state. Fresh no-selector process starts empty using the same v2 bootstrap; no previous process is consulted.
- Slot records use no backing TTL; coordinator enforces absolute logical expiry on access and bound accounting, and expired space is available for reuse. No read, reopen, validation or idempotent capture refreshes a deadline. Only successful branch mutations that historically refreshed logical TTL set a new one. Retire replaces only the target with an empty slot. Expired physical bytes may remain in a capped slot until lazy reuse or process teardown; this is not an erasure guarantee.

### Exact import deadline

One stock-only internal read captures the immutable selector value and its **exact absolute deadline** at the normal stock lookup/expiry linearization point. Decode the captured value after releasing the map lock. Bind this function to the same stock store and selector identity at construction, sampling the process clock already used by that store. Do not reconstruct a deadline from `InspectTTL`, add a generic storage contract, or insert an additional selector read in steady-state branch operations.

During v1 validation, calculate each effective deadline as the earlier of its persisted branch deadline and any nonzero backing deadline. After expiry filtering, persist that effective deadline in v2. Recheck expiry at publication and on v2 activation; an expired row cannot be served at equality even if its staging write succeeded earlier. A prepublication failure never writes the old selector and so preserves its exact remaining lifetime. A subsequent genuine branch mutation can refresh the effective deadline under its existing semantic rule.

### Branch-local commit and bounds

- Under short metadata ownership, reserve a slot and any positive live/preview quota delta; use target slot/branch serialization for mutations. Metadata is counters and IDs/deadlines only, not peer payloads. No global registry/selector lock, stock `Get`/decode, or peer gate spans encoding, backing write, external wait or callback on the mutation path. Independent operations needing their own available quota can read, mutate and commit while A is stalled; reservations are not live entries and cannot be stolen from an unfinished mutation. Use fixed-order or non-overlapping metadata and target locking; no waiter holds the registry lock waiting for a gate.
- Check the target deadline on each access. Maintain free slots and live/preview counters in metadata; normal operations do not sweep unrelated entries. When an admission cannot fit, reconcile expired entries using only bounded metadata before refusing; skip any slot reserved by an unfinished mutation. Claim an expired slot for reuse atomically in metadata and install the new branch with a new incarnation and one target-slot write. A rejected reuse releases its reservation without making the expired old record live.
- With the target gate held, check current incarnation, expiry, revision and operation-specific guards, derive one private candidate, encode it and attempt one atomic slot replacement. Only success promotes the committed target and finalizes reservations. A fail-before-swap rejects without publishing staged bytes; release reservations, leaving prior state live **subject to its original expiry** and reopenable. A successful swap must complete in-memory publication without a cancelable second write. Same-target observations serialize behind it; no re-open until drain. A mutation admitted before expiry may finish under that same held target gate with its precomputed deadline; it cannot be reacquired by a stale handle after expiry or result in a row visible after its own deadline.
- 3.4 is proven with A held at its **own** write boundary before the shared stock atomic map swap, and B's own write completed and observed while that barrier is still closed. No claim of progress when the entire backing map is stopped or when B requires a quota unit already reserved by A. No latency threshold and no global serialized peer encode.

### Captured authority and callbacks

- Stable binding continues to identify capsule/extractor/job context; it is not write authority. The host-private capture carries current coordinator ownership and branch incarnation. Existing live capture, including first trusted capture after reopen, is lookup/read-only, with no TTL refresh or job submission. An explicit fresh capture after expiry/retirement creates a distinct incarnation even on the same slot, binding and revision. Preserve the imported branch's pending authority internally; old port/attempt handles cannot attach themselves to its successor. Do not send the token to extractor, wire or SDK.
- Exact token check occurs inside every consequential target gate, including preview binding, capsule/source, pending job validation and merge (again after Await), injection validation/release and retire. Trusted execution scope derives capture; mismatched scope, child A-leg, expired row, old port and old incarnation fail without touching successor. Same live job continues only through a fresh trusted capture; keep the existing `Await`, merge validation and `Forget` behavior. A job already expired or consumed is not recreated. Rejection before Await cannot forget a successor-owned job.
- Carry the captured authority along the existing private, bounded turn correlation, including Open/release after an earlier binding. Release consumes a matching prepared marker and uses its handle; no release-side `CaptureMeta`, no write when marker is missing or stale. It only advances the watermark on the existing terminal-success boundary. A later callback already bound to the old turn cannot use stable IDs or a fresh capture to evade rejection. Keep genuine first trusted captures in allowed producer paths, including legitimate response-only candidates; missing authority for a continuation must fail closed, not be interpreted as a new capture. Validate correlation using the actual stock callback path, not hand-set test fields alone.

## Error Handling

Refuse construction with existing invalid-state errors plus content-free operation/phase context; do not degrade to empty, old, or partial authoritative data. For branch operations, preserve existing stale/revision/job errors and fail-open feature callback behavior; backing rejection retains the authoritative branch record. Do not reverse a scheduler result already consumed under existing policy or infer client release from a surviving pending record.

## Testing Strategy and Executable Acceptance Map

The exact selectors below are **planned tests**, not pretended existing tests or permission to run them. Add to the owning package tests after design and implementation approval. Feature-package cases use an SDK-shaped atomic store double with targeted fail-before-swap and channel barriers. The host-composed case repeats the selector switch/old-reader and peer-write discriminators on real `corestate.NewMem`, with no feature-to-core test import, and exercises actual constructor/port/scheduler wiring. Fake time belongs to the process owner; no sleeps, provider I/O or local race lane. One short watchdog per fixture protects joins, not throughput.

| IDs | Planned test | Executable fixture/assertion |
|---|---|---|
| 1.1, 1.2, 1.3, 1.4 | `TestV2SelectorOwnsImport` | Stock v1 encoding with exact deadline against the store contract double; fault early slot write, last slot write, readback and final selector write. Compare v1 bytes/remaining TTL at identical clock; old reader still opens. Mutate v1 then retry; prove new value, not staged old bytes. Interrupt after successful switch before coordinator escapes; stock-v1 reader rejects at the same key and v2-only restart succeeds. Fault unknown selector/missing or corrupt required slot; no fallback and no partial exposure. |
| 2.1, 2.4, 2.5 | `TestV2ReopenKeepsLiveDeadlinesAndBounds` | Seed distinct trusted scopes, opaque bytes and every persisted pending/release field; compare exact values across reopen and zero writes on reads/first live capture. Exercise both envelope-before-branch and branch-before-envelope, exact equality, and invalid zero branch deadline. Reduced capacity, intent or byte bounds below live data refuse the entire candidate; old selector unchanged. |
| 2.3, 3.1, 3.2, 3.4 | `TestV2BranchWriteIsolation` | Seed 1 and 1,023 peers off measurement; spy encoder and actual store namespace/key/bytes. Gate A's target write before backing swap, commit and observe B before releasing A; reject A, join, reconstruct on same backer and compare both targets. Repeat with A success. Exercise same-slot retire/reuse at same revision, late old handle and deadline equality; assert no successor write. Count exactly one target encoding/record write on each successful mutation and retire, zero peer encodes/selector writes; failed attempt cannot replace stored bytes. Verify quotas/preview reservations released and separate stock gate-free progress control. |
| 1.3, 2.1, 2.2, 2.3, 3.3, 3.4 | `TestCompactionExclusiveReopenRetainsJobAuthority` | Exercise the feature-host constructor seam plus real stock memory store and scheduler with a gated synthetic runner; prove the frozen v1 reader rejects the published selector, and a gated target's persistence does not serialize an independent stock slot write; capture old handle, use same store/clock/scheduler after drain and build the replacement pair, trusted capture read-only, await same job through real resultmerge, one merge and Forget, zero resubmit. Wrong scope, old handle and expired job negatives never mutate/impersonate. Compile and reject candidate and publish another generation against original process; no importer or coordinator replacement. New process and fresh store have no old branch. |
| 2.1, 2.3 | `TestV2PreparedReleaseRequiresCapturedIncarnation` | Follow pre-request/open/terminal callbacks with actual matching metadata; validate pending injection survives reconstruction without ephemeral release proof. Prove matching new turn commits once; retired/expired and recaptured same binding/revision/boundary receives neither late release write nor old preview bind. Observe no stale release Capture/Await/Forget; assert unchanged canonical event. |

Planned focused commands from the future authorized implementation checkout:

```sh
go test -p=1 -count=1 -timeout=45s -run '^(TestV2SelectorOwnsImport|TestV2ReopenKeepsLiveDeadlinesAndBounds|TestV2BranchWriteIsolation)$' ./internal/plugins/features/compactioncontinuity/state
go test -p=1 -count=1 -timeout=45s -run '^TestCompactionExclusiveReopenRetainsJobAuthority$' ./internal/standardplugins/featurehost
go test -p=1 -count=1 -timeout=35s -run '^TestV2PreparedReleaseRequiresCapturedIncarnation$' ./internal/plugins/features/compactioncontinuity
```

Require named execution, not a zero-test success. Include a focused stock-store deadline/read test that verifies one matched value/deadline pair through concurrent replacement, missing/expired behavior, and decoding outside the lock. First characterize stock global write, wrong-target rebinding and blocked peer at the behavioral assertions; keep guard/setup/compile failures distinct from RED. Existing correction-vs-late-result, typed trust and generation-construction cases remain regression controls. The issue's matched work comparison uses near-empty, 100 and maximum supported populations without increasing the bound; 10,000+ is a separate capacity decision.
