# Requirements Document

## Introduction

Operators using optional control-plane usage analytics can currently have an observed-usage append delay the completion it accompanies. This companion to [High-Concurrency Performance Hardening](../high-concurrency-performance-hardening/requirements.md) specifies the opt-in tradeoff for [#2062](https://github.com/aiproxer/aiproxer-enterprise/issues/2062): decouple the optional append from completion, with delayed or missing analytics possible and observable. The synchronous default and mandatory recording guarantees do not change.

## V1 Slice

- **Delivers:** A startup opt-in for bounded, best-effort recording at the existing control-plane observed-usage boundary.
- **First consumer:** Operators using control-plane usage reports who prefer request completion not to wait for optional analytics storage.
- **Safe degradation:** Drop events that cannot be admitted, without falling back to a synchronous append. Expose the loss even when metrics are unavailable. Refuse the mode where the effective policy requires usage recording.

## Deferred

- Durable delivery across restart, retries and replay, and cross-node coordination — follow-up TBD if needed.
- Per-tenant partitions or tuning, additional observers or execution paths, and a generic queue or recorder abstraction — follow-up TBD if needed.
- Live changes to mode or limits, new diagnostics surfaces, and throughput or isolation claims — follow-up TBD with evidence. The setting name, concrete limits and drain durations are design decisions, not approved requirements.

## Boundary Context

Only the optional observed-usage analytics append changes. Audit, required recording, financial and accounting evidence, usage enforcement, other observers and recorder consumers, and SDK contracts are out of scope and retain their existing behavior. This mode does not acknowledge durable delivery, promise complete reports, or change what is sent to a caller or inference backend.

## Requirements

### Requirement 1: Explicit activation and required-usage safety

**Objective:** As an operator, I want to choose whether analytics may be delayed or lost without weakening mandatory recording.

#### Acceptance Criteria

1. While the operator has not explicitly opted in at startup, AIProxer shall retain the current synchronous control-plane observed-usage behavior.
2. If the effective startup policy requires pre-work recording and includes usage among the required categories, AIProxer shall reject asynchronous optional-usage configuration, without falling back to a different mode.
3. If an effective reload candidate would combine asynchronous optional usage with required pre-work usage, AIProxer shall reject it before publication and keep the current configuration and recording service active.
4. While control-plane recording is disabled or unavailable, AIProxer shall neither start asynchronous usage recording nor report it as active.

### Requirement 2: Bounded non-blocking admission and visible loss

**Objective:** As an operator, I want optional analytics to stay within a finite retention envelope and to know when reports can be incomplete.

#### Acceptance Criteria

1. While asynchronous optional usage is active, AIProxer shall bound retained events by documented finite event-count, per-event byte, and aggregate byte limits, including any event undergoing an append.
2. When accepting an event for asynchronous recording, AIProxer shall retain only independently owned, normalized usage data, without retaining the source request or credentials.
3. When optional usage arrives in asynchronous mode, AIProxer shall make the admission decision without waiting for queue space or storage I/O, and shall not delay request completion for the append.
4. If a new event cannot be admitted because admission is closed or a retention bound would be exceeded, AIProxer shall drop that event without evicting already admitted work or falling back to an inline append.
5. When optional usage is dropped or abandoned before an append attempt, AIProxer shall expose a safe reason and count, and shall make recording degradation visible to operators even when metrics are disabled or unavailable. The notice shall not contain event payloads or identifying data.

### Requirement 3: Ordering and truthful analytics

**Objective:** As a usage-report reader, I want received events to retain their original meaning and reports not to imply complete delivery.

#### Acceptance Criteria

1. When processing admitted events, AIProxer shall attempt append at most once per event, in admission order, without ordering guarantees relative to synchronous categories.
2. When attempting append for an admitted event, AIProxer shall preserve its original timestamp, scope and identity, and existing storage deduplication semantics.
3. If an append fails or its outcome is unknown, AIProxer shall preserve existing recording-failure reporting and shall not report the event as confirmed persisted or as an unattempted drop.

### Requirement 4: Reload continuity and bounded shutdown

**Objective:** As an operator, I want reload and shutdown not to disrupt accepted work or close storage while an append can still use it.

#### Acceptance Criteria

1. When reloading configuration or rejecting a candidate, AIProxer shall preserve the live asynchronous recording service and its admitted work without duplication or reset.
2. When shutdown begins draining optional usage, AIProxer shall close admission and allow accepted work to drain only within one documented finite budget, without extending the host shutdown deadline.
3. If the drain cutoff leaves queued events unattempted, AIProxer shall abandon and count them once, separately from events whose append has already started.
4. When closing recording dependencies, AIProxer shall wait for the asynchronous worker to exit before closing any store or resource it uses.
5. If the worker cannot be joined by the shutdown deadline, AIProxer shall report a retryable close failure and leave its dependencies open; a retry shall not reopen admission or restart the drain budget.
