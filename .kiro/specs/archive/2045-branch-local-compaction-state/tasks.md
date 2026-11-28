# Implementation Plan

Delivery: one focused compaction-continuity slice against the intended main base. The first task requires the accepted #2048 lookup behavior: capture under lock, decode after unlock. If absent, wait for #2048 rather than grafting its broader store change into this slice. The stock process compaction coordinator is the first consumer; #2060 starts only after this state contract lands. A 10,000+ branch capacity decision is deferred; the supported bound stays unchanged.

- [x] 1. Read the stock selector with its exact backing deadline
  - Capture one immutable value and its absolute deadline under the existing store lookup lock. Reuse normal absence and expiry-at-equality behavior; decode outside the shared lock and leave public store behavior unchanged.
  - An overwrite cannot mismatch the captured value and deadline. A blocked decode does not hold up an unrelated read or write. Verify missing, expired and nonexpiring records without changing TTL.
  - _Requirements: 1.1, 1.2, 2.1, 2.4_
  - _Boundary: Exact selector read — stock memory store_
  - _Validation: focused stock memory store lookup, deadline and decode contention tests_

- [x] 2. Establish the authoritative registry format
- [x] 2.1 Publish only a validated complete registry
  - Define the bounded private selector and complete slot representation. Read the legacy value with the exact backing deadline and use the earlier applicable branch deadline. Refuse unsupported states and lower bounds that cannot fit without eviction.
  - In a quiesced fixture using the exact-read contract, write and verify every inactive slot before replacing the selector once. First/middle/last staged-write, readback and final-selector faults leave old v1 bytes and deadline intact. A retry reads the then-current v1. Test both effective deadline orderings and expiry at publication. The frozen v1 reader rejects the committed switch.
  - _Requirements: 1.1, 1.2, 1.3, 2.4_
  - _Boundary: Selector and slot codec — staged import and publication_
  - _Depends: 1_
  - _Validation: TestV2SelectorOwnsImport_
- [x] 2.2 Open only the selected complete registry
  - Open fresh stores as empty v2 with all required slots. Reopen only v2 after interruption following a committed switch, restoring complete live data without writing or refreshing deadlines.
  - A malformed selected-v2 selector, unknown selector, missing or corrupt required slot, or reduced live branch, byte or intent bound refuses activation. With obsolete v1 data or staged empty slots present, verify no fallback or fresh empty bootstrap. At expiry equality, no branch is served or counted live.
  - _Requirements: 1.3, 1.4, 2.1, 2.4, 2.5_
  - _Boundary: Selector and slot codec — opening and refusal_
  - _Depends: 2.1_
  - _Validation: TestV2ReopenKeepsLiveDeadlinesAndBounds_

- [x] 3. Persist branch mutations and retirements independently
- [x] 3.1 Own quota reservations and exact target commits
  - Use target-only gates and bounded slot/live/intent metadata. Reserve quota before writes, publish target state only after the write succeeds, and unwind reservations on failure. Ordinary operations check target expiry without sweeping peers; capacity pressure may reconcile bounded metadata.
  - Mint an independent incarnation when reusing a slot, and check incarnation and revision inside the target gate. Stale attempts cannot make a write even if binding and revision collide.
  - Stall target A immediately before the backing swap. An independent target B with enough unreserved quota commits and an independent read observes B before A is released. On refusal, A retains its prior payload and deadline live and after reopen. On success its new record survives reopen. B survives both arms.
  - _Requirements: 2.3, 2.4, 2.5, 3.1, 3.2, 3.4_
  - _Boundary: Branch coordinator — commit, quota and incarnation_
  - _Depends: 2.2_
  - _Validation: TestV2BranchWriteIsolation, exact slot/refusal and capacity controls_
- [x] 3.2 Apply target commits to the existing branch mutations
  - Route capture, capsule/source, job, preview and injection updates and retirement through the same target commit rule. Reads and existing live capture never mutate deadlines.
  - Each committed mutation or retirement uses one target serialization/write, zero peer encodes/writes and zero selector rewrites across near-empty, 100 and maximum supported populations. Reads, idempotent captures and stale refusals perform zero writes. Preserve surviving peers, pending job/preview/injection contents and existing revision rules.
  - _Requirements: 2.1, 2.3, 2.4, 3.1, 3.2_
  - _Boundary: Existing branch mutation APIs and branch-specific state_
  - _Depends: 3.1_
  - _Validation: existing branch operation tests, per-mutation work counters and matched branch-count receipt_

- [x] 4. Preserve captured authority through the existing lifecycle
- [x] 4.1 Carry trusted branch authority through retained job merge
  - Bind the process parent port's trusted capture to the exact coordinator and branch incarnation; remove stable-binding-only mutation paths. Check before awaiting a job and again before publishing its result.
  - A correct fresh capture can merge the same valid retained job without resubmitting. Old handles, wrong scope, retired/reused slots and expired jobs cannot affect successor state or forget successor work. Keep existing scheduler and resultmerge policy, including successful consumption.
  - _Requirements: 2.1, 2.2, 2.3_
  - _Boundary: Integration — host parent port and retained job/result adapter_
  - _Depends: 3.1, 3.2_
  - _Validation: focused parent port and resultmerge checks for old handle and retained job_
- [x] 4.2 Require captured authority at preview, open and release
  - Carry the branch handle through existing private turn correlation and the prepared marker. A release uses the matching handle and cannot recapture authority based on a stable key, reused revision, or missing marker.
  - Exercise the preserver's existing callback/marker entry points with its parent port test double, without host construction. A missing, consumed or stale marker cannot recapture authority or advance state. Verify legitimate first trusted capture, including response-only cases, and one watermark update for one valid terminal release. The joined stock check is in 5.2.
  - _Requirements: 2.1, 2.3_
  - _Boundary: Existing compaction preserver and private turn-marker correlation_
  - _Depends: 4.1_
  - _Validation: TestV2PreparedReleaseRequiresCapturedIncarnation plus production callback-order controls_

- [x] 5. Integrate the stock owner and reconstruction
- [x] 5.1 Bind process clock and stock selector read
  - Make the existing compaction constructor pair independently reusable, forwarding the same process clock and exact stock lookup without reconstructing unrelated process observers. Keep generation compilation, publication and rollback as borrowers.
  - The stock process owns one coordinator and borrows one scheduler. Generation accept/refusal does not switch state; a fresh process has a fresh store and cannot import from a previous process.
  - _Requirements: 1.1, 2.1, 2.4, 3.3_
  - _Boundary: Integration — existing process compaction constructor and generation borrow_
  - _Depends: 1, 2.2, 3.2, 4.1, 4.2_
  - _Validation: focused process-construction, fresh-process and generation recreation controls_
- [x] 5.2 Verify the stock callback authority path
  - Use the constructor pair from 5.1 and the real parent port, driving actual stock pre-request, open and terminal callbacks. For the pending-injection case, drain the fixture and rebuild the same pair on its retained store, clock and scheduler, without requiring the broader 5.3 verification fixture. The injection survives without restoring stale turn proof. Stale or missing continuation authority cannot recapture or change successor state or canonical history; a new valid turn advances once. Keep legitimate first trusted captures, including response-only cases.
  - _Requirements: 2.1, 2.3_
  - _Boundary: Integration — composed callback ordering using the stock coordinator and parent port_
  - _Depends: 4.2, 5.1_
  - _Validation: stock callback-order and pending-injection reconstruction controls_
- [x] 5.3 Support exclusive reopen through the existing stock construction
  - Exercise exclusive handoff through the reusable constructor pair from 5.1. The caller stops admission and joins old mutators before reopening on the exact store, clock and scheduler; feature-host close and generation reload are not barriers. Only prepublication refusal leaves the old pair resumable; commit selects only the successor.
  - Follow the same valid pending job from before drain through a read-only first trusted capture, then one merge and Forget with zero resubmissions. Wrong-scope, old-handle and expired-job controls cannot mutate or forget successor work. On the real stock store, assert stale reader refusal, expired branch exclusion and peer-write progress while an eligible target write is stalled. Link the exact-head work comparison from 3.2; reuse the generation and fresh-process controls from 5.1.
  - _Requirements: 1.1, 1.2, 1.3, 2.1, 2.2, 2.3, 2.4, 3.3, 3.4_
  - _Boundary: Integration — exclusive stock reconstruction and retained job authority_
  - _Depends: 3.2, 5.1, 5.2_
  - _Validation: TestCompactionExclusiveReopenRetainsJobAuthority, applicable contract/CI and spawned product smoke_

## Feature completion gate

- [x] Verify the delivered revision on main and archive the spec. See [validation evidence](validation.md).
