# Optional Usage Analytics Queue

## Overview

`control_plane.async_optional_usage: true` opts the stock process into bounded deferred append for observed-usage analytics. The existing observer still normalizes the event during the request. An admitted snapshot is appended once by the process worker. Requests do not wait for storage, queue space, or a logging sink. Reports can lag or omit events. Synchronous recording remains the default.

### Goals

- Remove optional ledger wait from canonical and wire completion through the existing shared observer.
- Keep the usage record's original meaning, make losses visible, and preserve a safe shutdown order.

### Non-Goals

See the requirements' Deferred section. No durable replay, retries, per-tenant queues, live queue reconfiguration, or general observer support.

## Boundary Commitments

**Owns:** admission, delivery and loss reporting only for the process-owned control-plane observed-usage observer. `ProcessServices` owns queue lifetime and joins its workers; a generation borrows the observer without owning or starting it.

**Out of boundary:** authoritative metering and billing, usage limits, terminal accounting, audit, pre-work gates, other observer registrations, SDKs, and ledger schemas. They keep their existing call paths. Delayed records carry their original timestamps and attribution, and never act as a work authorization or delivery acknowledgement.

**Allowed dependencies:** the existing control-plane usage normalizer and recorder, the process logger and metrics registry, and the process pre-close drain. No new persistence or dependency.

**Revalidate** if observer routing changes, normalized usage or scope starts retaining a new reference, effective recording policy moves, or process/store close ordering changes.

## Architecture

| Component | Responsibility | Requirements |
|---|---|---|
| Typed startup setting and effective candidate classifier | Keep the default, reject an incompatible effective policy, and classify changes that would replace the process-owned service as restart-required | 1.1, 1.2, 1.3, 1.4, 4.1 |
| Existing usage adapter and owned snapshot | Normalize at the existing boundary, copy exact normalized values, and deliver only to the process queue when enabled | 1.1, 2.1, 2.2, 2.3, 3.2 |
| Usage-only FIFO and worker | Charge retained snapshots, reject newest on overflow, append at most once in order, and partition attempted from unattempted outcomes | 2.1, 2.3, 2.4, 3.1, 3.2, 3.3, 4.2, 4.3 |
| Process-owned loss reporting | Count bounded reasons, expose degraded recording status, and report exact cumulative counts without relying on metrics | 2.5, 3.3, 4.3 |
| Process drain | Freeze admission, cancel work at one fixed cutoff, and fence store closure behind join | 4.1, 4.2, 4.3, 4.4, 4.5 |

```text
generation usage observer chain
  control-plane observer -> FromUsage -> stock inline append [default]
                                     \-> own and offer -> FIFO -> recorder [opt-in]
                                              |            |
                                       rejected offer   abandoned queue
                                              \-> bounded reason counts / status -> warning
  other observers -> existing paths
```

### Configuration and Candidate Policy

- The new boolean defaults to false. Reject it together with enabled `required_pre_work` and a normalized required category of `usage`. Check the effective values at startup and reload, including a direct `ProcessServices` build or direct candidate compile. Reuse the same typed predicate to avoid differing case, whitespace or default handling.
- Classify changing the async boolean as restart-required. With either side configured for async, changing `control_plane.enabled` also needs restart: an enabled/disabled transition would allocate or retire the process-owned recorder and its queue. Leave both-false reload behavior untouched. The existing store-topology restart rule remains.
- Create the queue only after the ordinary control-plane recorder is available and the remaining process construction can succeed. On startup with a disabled or unavailable capability, do not create a queue or emit an active notice; preserve the existing disabled/unavailable behavior. Install the same optional observer in every generation of an eligible process. Candidate compilation and rollback do not mutate queue state.
- Emit a safe startup notice only for active mode, identifying the limits and that reports can be delayed or incomplete. Required categories other than usage and their gates are unaffected.

### Snapshot and Admission

- Only `Normalizer.FromUsage` output enters the queue. Take independent ownership of dynamically sized string backing, scope role/claim/label entries and mutable detail values. Use the existing typed event and its scope presence values. Keep a stock-field ownership test that detects a newly retained reference. Never store the source event, request context, raw usage, credentials or a request-owned buffer.
- Admission charge is the sum of owned variable payload bytes, including all copied strings in the normalized event, correlation, detail and scope (map keys as well as values). Fixed normalized structures and bounded collection entry overhead are additional, bounded by the event count and existing scope-cardinality limits. This is a logical retention limit, rather than a whole-process heap limit. Use capped, overflow-safe size arithmetic before copying. Preserve timestamps, dedupe key, exact string bytes and known-vs-unknown values without a serialization round-trip.
- V1 limits: **16 events total, 64 KiB of owned variable payload per event, 1 MiB aggregate derived from count × per-event cap**, including the in-flight append. Use a fixed FIFO with cleared slots and one in-flight charge. There is no second queue or worker per event.
- Check closed/full early and again when publishing the independently owned snapshot. The successful publication fixes FIFO order. Keep locks around only queue and budget bookkeeping; no normalization, copying, logging or ledger call under that lock. Request-local normalization and copy work is outside the retained queue bound and part of the profile comparison. Rejections leave the existing queued work intact and never call the recorder inline.

### Delivery and Visibility

- One process-owned worker claims the oldest event under the same lock as cutoff. Claim is the attempted transition: the worker calls `RecordBestEffort` once with the original event and an independent append context, capped at the earlier of **5 seconds per append** and any fixed drain cutoff. Context cancellation of the originating request does not retract accepted work. The worker holds the in-flight charge until the call returns.
- Preserve recorder policy, validation, append-failure status and ledger deduplication. A failure, timeout or ambiguous result after claim is an attempted outcome; it is never retried, counted as an unattempted drop, or reported as persisted. A recorder zero result is not success evidence.
- Count each unattempted loss once under fixed reason codes: `closed`, `queue_full`, `event_too_large`, `invalid_evidence`, `drain_cutoff`. Existing safe normalization still runs; in opt-in mode its rejections count as `invalid_evidence`. Reuse the existing control-plane degradation status; the bounded drop reason and count go to telemetry. A dropped event never changes the client outcome.
- The queue updates counters and status without calling the logger or database. A single process-owned warning reporter consumes a coalesced wakeup and fixed counters. It emits the first loss promptly, then reports changed cumulative totals by reason at most once per second, and flushes final totals at shutdown. It is separate from the DB worker so a stalled append cannot defer all metrics-off notifications; it uses the existing warning sink. There is no event-level log backlog. If the sink is suppressed, status still degrades; exact metric-free counts require an enabled warning sink. No identifiers or payloads appear in warnings or metric labels.

### Shutdown

1. Keep the host's existing order: stop accepting requests, finish accepted requests and generation cleanup, then drain process observation producers before closing dependencies. Initiate optional-usage drain on reaching that pre-close boundary, before waiting for the existing borrowed producer fence, for both host close and direct process close.
2. On the first drain call, close admission and fix one deadline at the earlier of its host context deadline and **6 seconds from drain start**. Current context cancellation can shorten the cutoff. A queued event is claimed only while the cutoff permits it. Cutoff cancels the append context and clears/counts pending events even if the current append ignores cancellation. The cutoff callback does not wait for logging or storage.
3. Join both worker and reporter before reporting successful drain or closing dependencies. A deadline with outstanding work returns a retryable close failure; storage and other process dependencies stay open. A subsequent close observes the same closed admission, cutoff and counters and may join finished workers. It cannot extend the budget for new attempts. Direct `ProcessServices.Close` must not wait indefinitely for a context-ignoring dependency; after cutoff it reports an outstanding join until one succeeds.
4. No admitted events exist during pre-publication rollback. The process drain handles any workers already started, and nothing starts in a candidate generation.

## File Structure Plan

| Path | Change |
|---|---|
| `internal/core/config/control_plane.go` | Typed boolean and shared effective-policy guard |
| `internal/core/configreload/policy.go`, `internal/core/configreload/inventory.go` | Classify pre-publication invalid combinations and document startup-fixed mode |
| `internal/infra/controlplane/observers/usage_observer.go` | Keep single normalization seam and select inline recorder or deferred delivery |
| `internal/infra/controlplane/observers/optional_usage_queue.go` | Own event snapshot, bounded queue, worker, counters and drain |
| `internal/infra/runtimebundle/control_plane.go`, `internal/infra/runtimebundle/process_services.go` | Compose one queue, project the observer and join at the existing pre-close fence |
| `internal/infra/metrics/` | Register one bounded-reason loss counter with the existing process registry when enabled |
| `docs/operations-limits.md` | Config example, limits, visibility, warning codes and restart/close behavior |

## Testing Strategy

| Proof | Required result |
|---|---|
| Effective settings and actual host reload (1.1–1.4, 4.1) | Default mode has no queue; disabled/unavailable never active; startup and conflicting candidate refusals; accepted and rejected reloads preserve one live observer and admitted work; non-usage required records remain on their old path. |
| Composed canonical and wire completion with a blocked append (2.1–2.5) | Off mode waits as before; on mode completes and unrelated requests progress while the append gate is still closed. Saturation and oversized inputs drop newest, maintain the exact bound including in-flight, and generate safe metrics-off warnings while the append remains blocked. |
| Snapshot and SQLite/PostgreSQL parity (2.2, 3.1–3.3) | Mutating source containers after admission does not change the record. Preserve FIFO attempt order, timestamp, scope presence, dedupe key and stored projections; block and fail an append without retry or false persistence. Audit and financial evidence retain their existing outcome/counts. |
| Host and direct process shutdown (4.2–4.5) | Short context and blocked appender exercise accounting on both sides of the claim cutoff; queued work is counted once, in-flight is not counted as abandoned, first close leaves owned stores live, and orphans neither worker. Release latch; retry joins and closes once without fresh deadline or new attempts. |
| Matched profile comparison | Stock default, opt-in with healthy store, and opt-in with slow/faulted store on the exact candidate. Record completion latency, retained bytes/count, loss and terminal parity; avoid a profile-independent throughput claim. |
