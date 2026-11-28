# Implementation Plan

Delivery: one focused slice against current main. The first consumer is the stock control-plane observed-usage observer in the standard runtime.

- [x] 1. Define when deferred usage analytics is permitted
  - Add the typed startup-only option with the default off. Reject an enabled effective configuration that combines it with required pre-work usage, including case and whitespace normalization.
  - Reject conflicting reload candidates before publication. Require restart for option changes, and for control-plane enablement changes when the option is configured; preserve existing behavior for processes that do not opt in.
  - Focused tests distinguish omitted, explicit false, disabled, compatible required categories, and effective incompatible startup and reload policies. Leave host publication and service creation to integration.
  - _Requirements: 1.1, 1.2, 1.3, 4.1_
  - _Boundary: Typed startup setting and effective candidate classifier_
  - _Validation: go test ./internal/core/config ./internal/core/configreload_

- [x] 2. Retain and deliver only bounded owned analytics
  - Snapshot the existing normalized usage values without retaining the source context or shared backing. Account for all copied variable bytes, with stable scope presence, timestamps and dedupe identity.
  - Deliver admitted events in FIFO order with one append worker, one independent timeout per attempt, and no retries. Keep the in-flight event charged and reject the newest event on excess count or size.
  - Own the claim-versus-cutoff transition and reason counters here. The first drain closes admission; cutoff cancels the append and releases/counts only unattempted entries. Retry observes the same closed service and cutoff.
  - A blocked append leaves admission independent of the store. Post-admission mutation and a stock-field ownership regression guard prove that no request backing survives. Verify invalid, full, oversize, abandoned and attempted-but-uncertain outcomes with exact attempt/drop counts.
  - _Requirements: 2.1, 2.2, 2.3, 2.4, 3.1, 3.2, 3.3, 4.2, 4.3_
  - _Boundary: Existing usage adapter and owned snapshot, Usage-only FIFO and worker_
  - _Validation: go test ./internal/infra/controlplane/observers_

- [x] 3. Report unattempted loss without waiting on the request path
  - Project task 2's fixed-reason counters into the existing warning sink and a metrics counter when configured. Update the existing degradation status. Coalesce safe warnings without making request admission or the storage worker wait on the logger.
  - Flush and join the reporter using the same drain deadline and retry rules, without reclassifying any delivery outcome.
  - With metrics disabled, a blocked append still permits an exact loss warning through an enabled warning sink. A deliberately blocked warning sink cannot stall requests or allow premature close; releasing its latch lets retry finish.
  - _Requirements: 2.5, 3.3, 4.4, 4.5_
  - _Boundary: Process-owned loss reporting_
  - _Depends: 2_
  - _Validation: go test ./internal/infra/controlplane/observers_

- [x] 4. Compose opt-in analytics into the stock process
- [x] 4.1 Establish process ownership and candidate checks
  - Instantiate one process service only when recording is available and opted in, and register loss metrics once when enabled. Default-off with an available recorder, disabled, and unavailable startups create no queue and emit no active-mode notice.
  - Enforce the effective-policy guard on direct process build and direct candidate compile. Admit records directly through the owned service before stock observer dispatch is wired. With work still pending, accept a compatible reload and refuse a conflicting reload; verify both preserve the same service, queued order and count.
  - _Requirements: 1.1, 1.2, 1.3, 1.4, 4.1_
  - _Boundary: Integration — control-plane and process ownership, candidate guard, process metric registration_
  - _Depends: 1, 2, 3_
  - _Validation: focused startup, unavailable-store and candidate/reload tests in runtimebundle_
- [x] 4.2 Fence host and direct process shutdown
  - Initiate the optional drain at the existing process pre-close boundary before waiting for the borrowed producer fence. Run neither storage nor pool closers until worker and reporter join.
  - With startup rollback there is no admitted work or orphaned worker. With a context-ignoring append, deadline refusal leaves dependencies open, counts only unattempted entries, and retry after release closes resources once without restarting the budget. Cover both host and direct process paths.
  - _Requirements: 4.2, 4.3, 4.4, 4.5_
  - _Boundary: Integration — process pre-close drain and owned dependencies_
  - _Validation: focused rollback, blocked shutdown and retry tests in runtimebundle_
- [x] 4.3 Route the stock analytics observer through the process service
  - Replace only the optional observed-usage leaf in the existing chain when opted in. First prove composed dispatch preserves the synchronous default, chain order, required recording, audit and billing behavior.
  - With an owned controllable store, show canonical and wire completions, including an unrelated request, finish before the append latch releases with mode on and still wait with mode off. Saturation and oversize drops warn with metrics off before releasing the latch.
  - Then verify persisted SQLite and PostgreSQL rows agree on normalized storage, timestamp and dedupe, with exact required-evidence parity. Only after those checks compare healthy, blocked and faulted off/on profiles with the same fixture and exact head.
  - Deliver the setting example, operational limits and retry behavior with this consumer.
  - _Requirements: 1.1, 2.3, 2.4, 2.5, 3.2, 3.3, 4.1_
  - _Boundary: Integration — observer chain, composed completion, ledger parity and operator configuration_
  - _Depends: 2, 3, 4.1, 4.2_
  - _Validation: composed canonical/wire latch and parity controls, matched profile arms and applicable local CI_

## Feature completion gate

- [x] Verify the delivered revision on main and archive the spec. See [validation evidence](validation.md).
