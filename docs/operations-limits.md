# Unrecoverable failures, resource limits, and supported deployment

This page is the operator-facing answer to three questions: what does the process survive, what must it run on, and what bounds the work it accepts. It records implemented behavior and links the owning code. Where a limit does not exist, it says so instead of implying protection.

It makes no throughput or capacity claim. Measured capacity, profiles, and multi-user sizing are separate evidence; this page only quantifies the bounds any such measurement has to work within, and must be updated when one of them changes.

## Failure classes and what the process survives

| Failure class | Examples | What happens | Can the process continue? |
| --- | --- | --- | --- |
| Recoverable panic in an owned goroutine | nil dereference inside a request, attempt, stream reader, hook stage, worker callback | The boundary recovers, reports a classified error with a server-side sanitized stack, and gives the affected operation a truthful terminal outcome. Other streams and tenants keep running. | Yes, when the boundary is contained and no shared state was left half-updated |
| Go runtime throw | concurrent map write, map race inside the runtime, stack exhaustion, `Goexit` misuse | `recover` cannot intercept a runtime throw. The process terminates. | No |
| Native fault | segfault in cgo/SQLite/driver code, out-of-memory in a native allocator | The process terminates or the OS kills it. | No |
| OS kill / OOM killer / node loss | cgroup memory limit, `SIGKILL`, node eviction | The process terminates without draining. | No |
| Deadlock or non-cooperative goroutine | provider `Cancel`/`Close` that ignores its context, a stuck store call | Timeouts release the *waiter*; they cannot kill the goroutine. Capacity can stay consumed until the goroutine returns, the lease expires, or the process restarts. | Partially — degraded capacity, not recovery |

Isolation boundaries and their evidence: `internal/core/safety`, `internal/stdhttp/recovery.go`, `internal/core/runtime/panic_map.go`, `internal/core/stream`. Integrated multi-tenant certification and the individual launch sites it covers are tracked separately from this page.

**What restart and load balancing cannot do.** A supervisor restart, a rolling deployment or a load balancer moves new traffic; none of them preserves an active stream. Clients of a killed process see a broken stream (EOF or connection reset) and must retry. Durable stores (continuity, secure sessions, concurrency leases, usage authority, billing) survive a restart; memory-backed state does not. A request that was already mid-stream cannot be replayed transparently after output began — the proxy does not retry after the first downstream content event.

**Supervision expectation.** Run the process under a supervisor that restarts on exit and distinguishes exit codes (below). Do not run more than one process against a single SQLite file, and do not treat a running process as proof that its dependencies are healthy: `/healthz` is liveness-only (see next section). Under memory pressure the process is killed rather than slowly degrading, because Go has no reliable pre-OOM admission; size the container for peak concurrent bodies, streams and sessions (bounds below) plus headroom.

## Supported deployment shape

One OS process is the supported serving and coordination unit. Each process owns its own generations, pins, reload coordinator, routing affinity, self-defense state and feature caches.

| State | Backends | Shared across replicas? |
| --- | --- | --- |
| Continuity / B2BUA A-legs | `memory` (default), `sqlite`, `postgres` | Only `postgres`: one logical database via `continuity.postgres_dsn`. `memory` and `sqlite` are per-process. |
| Secure sessions | `memory` (default when enabled), `sqlite`, `postgres` | Only `postgres`: one logical database. Memory retention is bounded by LRU session eviction plus a per-session item cap; durable stores still require operator curation (see retained state below). |
| Concurrency leases (admission) | `memory`, `sqlite`, `postgres` | `postgres` reports `distributed_strict` enforcement scope; `memory`/`sqlite` report `advisory_single_process` and must not be read as a cross-replica limit. |
| Usage authority / metering journal / control plane | `memory`, `sqlite`, `postgres` | Only `postgres` is distributed-strict capable; SQLite is a per-host file. A memory-backed metering journal is bounded per process by `metering.journal.max_retained_facts` and a memory-backed control plane event ledger by `control_plane.max_retained_events` (see Configured resource bounds). |
| Proxy Memory | durable continuity required; own SQLite file or dedicated PostgreSQL pool | Only `postgres` on a shared logical database; SQLite is per-host. |
| Routing affinity (sticky backend) | `memory` only | **No.** Affinity is process-local. A sticky load balancer does not make it shared; there is no supported cross-replica affinity. |
| Generation, pins, reload coordinator, generation contexts | in process | **No.** A reload applies only to the process that received the trigger; each replica keeps its own active generation and in-flight pins. |
| Self-defense adaptive state, keepwarm epochs, prompt cache, model catalog runtime state, reasoning-output artifacts | in process | **No.** Restart-required; not replicated. |

**Multi-replica posture:** there is no distributed coordination, no cross-replica session affinity and no shared generation state. Sharing the PostgreSQL stores above lets replicas agree on durable records and strict concurrency limits; it does not merge their generations, reloads, pins or caches. Do not promise multi-replica stream continuity or coordinated reload without new evidence; no such evidence exists today.

Store selection and pool tuning are documented in [`database-persistence.md`](database-persistence.md).

## Health, readiness, and degradation signals

**Liveness: `/healthz`.** Mounted only when `diagnostics.enabled` is true, at `diagnostics.health_path` (default `/healthz`). `GET` returns `200` with `{"status":"ok"}`; any other method returns `405`. It performs no dependency, store, readiness or drain check — it answers "is this process able to serve HTTP right now", nothing more. Shutdown does not flip it before the listener closes. Source: `internal/core/diag/health.go`, `internal/stdhttp/mount_diagnostics.go`.

**Readiness: `<control_plane.query.path_prefix>/readiness`.** This is a protected control-plane JSON route, not a probe endpoint. It is mounted only when the control plane is enabled and query exposure is configured, a non-empty `diagnostics.shared_secret` is set, and a query service is wired; otherwise the route is absent (404). A successful call returns HTTP `200` with `components[]`, `executable_generation` and `posture`; the aggregate state is in the body, so a Kubernetes/load-balancer probe must parse it, or use an external prober.

- Component states: `ready`, `degraded`, `unavailable`, `disabled`.
- Component IDs: `metering_journal`, `billing_spool`, `control_plane`, `usage_authority`, `concurrency_authority`, `request_coordinator`, `attempt_coordinator`, `usage_snapshot`, `concurrency_snapshot`, `rating_snapshot`, `executable_generation`, `secret_guard_quarantine`, `terminal_recovery`.
- `posture.state` is the worst non-disabled component state; `posture.may_serve_strict` is false when a `distributed_strict` component (a PostgreSQL-backed strict authority) is not ready. A memory/SQLite backing reports `advisory_single_process` and never claims strict distributed enforcement.
- Reason codes are bounded (`disabled`, `store_not_ready`, `backing_unavailable`, `recording_failure`, `query_failure`, `retention_failure`, `redaction_failure`, `pending_terminal_work`). Source: `pkg/aipsdk/controlplane/readiness_report.go`, `internal/core/controlplane/readiness_report.go`.

**Readiness is observational.** No production request path gates on `may_serve_strict` or `EconomicControlReady`; they are report fields for a human or a prober. A degraded or unavailable component therefore does not itself refuse traffic — the operator decides.

**Other signals.** `aip_http_requests_total` / `aip_http_request_duration_seconds` (bounded `method`, `status_class`, `route_group` labels) expose 5xx shape; `aip_terminal_work_backlog` and `aip_terminal_work_oldest_age_seconds` expose recovery backlog *when a terminal-work processor is wired*; `aip_extension_stage_fail_open_skips_total`, `aip_secure_session_storage_unavailable_total`, `aip_secure_session_memory_sessions_evicted_total`, `aip_secure_session_memory_items_rejected_total` and the proxy-memory event counters expose explicit degradations. Panic diagnostics identify the boundary and operation and may include the panic type or a server-only stack. See the [panic containment contract](architecture.md#panic-containment-contract).

**Not signalled today:** a drain in progress, a drain that timed out, and per-rule admission saturation beyond HTTP status codes (decode-admission queue saturation *is* signalled via the `aip_decode_admission_*` series). Watch the shutdown exit code and the 429/503 ratio instead.

## Safe admission, drain, and shutdown

**Admission.** The built-in decode limiter is shared across runtime generations in the process. Decode admission is two-tier. At most `server.max_concurrent_decodes` requests decode actively (default `max(32, 4*GOMAXPROCS)`; an explicit value always wins). Arrivals beyond the active tier wait in a bounded FIFO queue (`server.max_decode_waiters`, default 10,000; `server.max_decode_wait`, default `2s`) *before* their bodies are read, so queued requests hold only headers/socket (kernel-buffered body is backpressure) and burn no byte budget while waiting. Admission rejects with `429` and `Retry-After: 1` only when the queue is full, the wait deadline expires, or the byte budget below cannot admit the request; a canceled or expired request context while queued is `503`. Setting `server.max_decode_waiters: 0` disables queueing (strict fail-fast). Queue counters (`aip_decode_admission_*`) and a rate-limited warning log make rejects observable. All three decode limits are restart-required (the limiter is process-owned). With built-in canonical ingress and a proven raw-capture lifetime, the same byte budget also covers retained request-body buffers through decode and synchronous traffic emission, including canonical fallback. If a reservation fails before a body error is detected, `429` can precede an otherwise applicable `400` or `413`. Body errors already detected still take precedence, including an identity request whose declared length exceeds the body limit. With a tight byte budget, short chunked and gzip bodies can finish in the read buffer and reserve their actual size. Longer bodies can reserve available capacity up to the body limit early to reduce later growth. Accepted wire requests use the captured source and its separate spool accounting, without retaining a canonical body buffer.

Unclassified raw-capture sinks keep legacy decode admission; the host warns at generation build with `reason=raw_capture_lifetime_unverified`. The ingress byte budget covers the frontend's charged buffers, including growth overlap; it is not a process heap limit. Concurrency rules, when enabled, deny at `max_active_requests` with a typed decision rather than an overload error. When a bound is missing, admission is unlimited and the limit must come from the deployment (container memory, per-tenant quotas, external rate limiting).

**SIGTERM / SIGINT** (the only shutdown signals; `SIGHUP` is reload, not shutdown):

1. The serve context is canceled; new reload triggers are rejected and in-flight candidate work is canceled.
2. `http.Server.Shutdown` stops accepting and waits for accepted requests, bounded by `server.shutdown_timeout` (default **15s**).
3. The serve worker is awaited, then the optional management listener (default drain **5s**) is closed.
4. The host is closed: wait for reload idle, retire generations with their pins drained, drain observation producers and lease recovery, close process services and tracing. `http.Server.Shutdown` does not wait for hijacked connections, so OpenResponses WebSocket sessions end when generation quiesce cancels their generation context in this step, not in step 2.
5. If every step succeeds, `serve` returns 0. If the HTTP drain or a close step fails or times out, the host is **not** force-closed underneath live handlers: the command logs the failure and exits `1`, and a later shutdown call retries only the unfinished components. A container that kills the process after its grace period ends any remaining streams abruptly.

Related: [`runtime-config-reload.md`](runtime-config-reload.md) documents reload triggers, field classes and the retained-generation budget (default 8, `retention-blocked` when exhausted, pinned streams are never killed).

**Startup.** `check-config` validates without activating plugins and exits `1` on invalid configuration. `serve` exits `2` for usage or multi-user CLI-gate errors and `1` for bootstrap, dependency, management-listener or serve failures. A control-plane store failure can degrade the capability instead of aborting startup when it is configured best-effort; durable session stores, strict authorities and exposed query surfaces fail startup. Do not start traffic on a process whose bootstrap failed and was restarted blindly by a supervisor without fixing the configuration: it will fail the same way.

## Configured resource bounds

Defaults are what the shipped configuration produces when the field is omitted. "Behavior at limit" is the observable outcome; a bound that only limits a wait, or that does not exist, is listed in the next section.

| Subsystem | Configuration | Default | Behavior at limit |
| --- | --- | --- | --- |
| Request body | `server.max_request_body_bytes` | 32 MiB or the smaller in-flight decode budget when omitted or `0` | `413` before decode |
| Discovered connector invocation | Derived from `server.max_request_body_bytes` for each generation | Twice the effective body cap plus 64 KiB for encoding and metadata, bounded to 1 MiB–2 GiB minus 1 byte. Peers that do not negotiate larger frames use 1 MiB. | `oversized_frame` before provider I/O |
| Active decode width | `server.max_concurrent_decodes` | `max(32, 4*GOMAXPROCS)` | Requests beyond the active width wait in the decode queue instead of rejecting |
| Decode queue bound | `server.max_decode_waiters` | 10,000 (`0` = strict, no queueing) | `429` + `Retry-After: 1` |
| Decode queue wait | `server.max_decode_wait` | `2s` | `429` + `Retry-After: 1` on expiry; `503` on request cancellation |
| In-flight decode and charged canonical body bytes | `server.max_inflight_decode_bytes` | 64 MiB | `429` + `Retry-After: 1`; an overweight single request is refused |
| HTTP server timing | `server.read_header_timeout`, `read_timeout`, `write_timeout`, `idle_timeout` | 10s / 30s / 120s / 120s | Read deadlines close a slow client; `write_timeout` bounds each response write (a stalled write), so a stream that keeps producing output stays open; idle keep-alive connections close |
| Outbound HTTP request lifetime | `http_client.client_timeout` | 120s | The standard upstream HTTP client ends the request when this total time elapses, even while it is receiving stream events. Set a duration longer than the longest stream the deployment supports, including upstream response headers and body. |
| Shutdown drain | `server.shutdown_timeout` | 15s | Serve exits `1`, host stays open; supervisor decides |
| Backend stream queue | `server.max_pending_wire_events` | `0` = **unlimited** | `ErrPendingQueueFull` fails the stream when configured |
| Failover attempts | `routing.max_attempts` | 3 | Attempt budget refuses further candidates; failover stops |
| Generation retention | `DefaultMaxRetainedGenerations` (code constant) | 8 | Reload returns `retention-blocked`; pinned streams continue |
| Executable generation lookup | `snapshotgen.Publisher` (code, no setting) | active + live-referenced + pending terminal-work generations | Drained generations are pruned on the next publication; `LookupExecutable` returns nil for a retired, drained generation. A request releases its live reference exactly once, including when settlement or release hands the remaining work to durable terminal recovery |
| Concurrency rules | `accounting.concurrency.rules[].max_active_requests`, `lease_ttl`, `renew_before`, `failure_behavior` | feature disabled; `60s`, `15s`, `fail_closed` when enabled | Deny at the limit; strict store failure denies (fail-closed) |
| B2BUA A-legs | `continuity.max_legs` | 100,000, memory store only | Oldest `last_seen` leg is retired |
| Secure-session memory retention | `secure_session.memory_max_sessions`, `secure_session.memory_max_items_per_session`, `secure_session.memory_max_evidence_bytes` | 10,000 sessions, 10,000 evidence rows per session, 64 MiB of estimated evidence bytes across the store | LRU eviction of idle sessions. When every session is in use, new sessions are denied. Local evidence is declined at either evidence cap. One quarantine audit row per session has a dedicated slot |
| Metering memory journal retention | `metering.journal.max_retained_facts` (memory store only; ignored by durable stores) | 10,000 facts (`0` selects the default; negative values fail validation) | An append past the cap drops the oldest prefix down to half the cap (minimum 1 fact) and logs `metering memory journal evicted oldest facts` with the dropped count. Evicted facts leave `List`; replaying an evicted fact stores it as new; a correction superseding an evicted fact fails with `ErrSupersessionTarget` |
| Control-plane memory ledger retention | `control_plane.max_retained_events` (memory store only; ignored by durable stores) | 10,000 events (`0` selects the default; negative values fail validation) | An append past the cap drops the oldest prefix down to half the cap (minimum 1 event) and logs `control plane memory store evicted oldest events` with the dropped count; the source-key index is rebuilt from the retained window. Evicted events leave every query view; replaying an evicted `SourceEventKey` stores it as new |
| Ingress self-defense | `access.self_defense.adaptive.auth_failures`, `window`, `initial_quarantine`, `max_quarantine`, `state_ttl`, `max_entries` | 5 / 1m / 1m / 2h / 24h / 100,000 | Deterministic eviction; quarantine `429` for that source |
| OpenResponses WebSocket | `websocket.max_queued_turns`, `max_queued_bytes`, `max_connection_age`, `idle_timeout` and `server.max_request_body_bytes` | 1 turn / 32 MiB configured queue / 60m / 5m / 32 MiB message limit | Read backpressure, graceful `413`/close, age or idle close |
| Auxiliary/compaction scheduler | feature config `worker.max_concurrency`, `worker.queue_capacity`, `result.max_count`, `result.ttl`, `extractor.timeout`, `result.max_bytes` | 2 / 16 / 16 / 2h / 8s / 4 MiB | `ErrQueueSaturated` (degrade, pin released), deadline cancel, `ErrResultTooLarge` |
| Terminal work processor | injected `ProductionOptions` claim TTL/limit/global/provider maxima/tick/renew | processor defaults 1m claim TTL, claim limit 1, global 1, per-provider 1, 1s tick; **no shipped command wires a store** (SDK seam only) | Claimed work waits on semaphores; retry 1s→30s; quarantine after retry exhaustion |
| Proxy Memory capture | code constants `capturePendingCap`, `captureQueueCap`, `captureWriteTimeout` | 1,024 pending turns / 256 write jobs / 5s | Expired-first eviction with a counted drop event; full queue drops the job and counts it |
| Keepwarm | `max_active_targets`, `max_concurrent_renewals`, `max_refreshes_per_idle_epoch`, `max_idle_duration` | 1,024 / 4 / 6 / 1h | Release of the warm target, refresh cap, epoch retirement |
| PostgreSQL pools | `database.max_open_conns`, `max_idle_conns`, `conn_max_lifetime`, `conn_max_idle_time` | no implicit defaults; `max_open_conns` required when a managed PostgreSQL store is enabled | Pool waits bound by request context; validation fails closed without it |

**Automatic request payload spilling.** The standard host’s bundled JSON HTTP create frontends automatically spill decoded content fragments at or above the inline threshold (default **64 KiB**) into request-owned memory slabs, charged against the process-wide resident spill ledger (default **256 MiB**, including provisional request captures). Spill never writes to disk and keeps no temporary files: a session borrows fixed 64 KiB pointer-free slabs from the ledger, publishes immutable extents inside them, and returns every slab to the pool after the owner and the last reader release it. Plaintext never leaves process memory, so no at-rest key, record framing, or filesystem cleanup participates in the request path. Slabs are cleared before reuse, so a later request can never observe another request's bytes, and content SHA-256 identities stay over the published plaintext.

The ledger admits whole 64 KiB slabs. A fragment larger than the remaining budget leaves its input inline, exactly as a below-threshold fragment does, and the session logs one `spill_budget_exhausted` diagnostic. The budget is a hard cap on resident spill memory rather than a heap/RSS limit for the whole process. A failure to read already-published content is an input error, not an inline fallback.

The inline threshold and the spill budget are typed operator configuration. Both keys are restart-required because the ledger is process-owned, and an invalid candidate is rejected at startup or reload with the last-good configuration retained:

```yaml
server:
  spill:
    threshold_bytes: 65536              # smallest fragment eligible for spill
    budget_bytes: 268435456             # process-wide resident spill budget
```

Omitted or `0` values keep the built-in 64 KiB threshold and 256 MiB budget. A positive `budget_bytes` must admit at least one 64 KiB slab, and `threshold_bytes` must not exceed the effective budget. The former `directory` and `encryption` keys are retired: spill is memory-only and process memory is never swapped to an operator-selected volume, so a configuration that still sets either key fails closed as an unknown field instead of silently ignoring it.

Borrowed-text consumers read a fragment directly from its slabs whenever they were carved as one contiguous block run — the common case, since fragments reserve their slabs in a single run — and fall back to one bounded buffered read for fragments that cross a block boundary or exceed one block. See [spill ownership](../internal/core/spill/session.go) and [ledger](../internal/core/spill/ledger.go).

The standard OpenResponses HTTP create and compact endpoints use the server request body limit as their aggregate decode ceiling, including for decompressed requests. Raising that limit does not raise individual content, JSON structure, or resource limits; the WebSocket message limit follows the transport ceiling below.

OpenResponses accepts explicit queue sizes from 8 MiB to 256 MiB. At mount, it
reserves enough queue space for one message at the effective limit plus 4 KiB
of read padding, within the 256 MiB ceiling. The WebSocket message limit is
therefore at most 256 MiB minus 4 KiB (268,431,360 bytes). If the configured
request body limit exceeds that ceiling, the WebSocket handler uses the
transport ceiling and logs a warning at mount with both configured and
effective byte limits. If an explicitly configured queue size needs to be
increased to reserve one message and the padding, mount also logs its
configured and effective queue limits. HTTP admission continues to use the
configured body cap.

Anthropic Messages requests rejected for body size receive HTTP 413 with
`error.type: request_too_large`, including in Claude Code hybrid mode.

Connectors enforce the invocation budget on Execute and keep at least 4 MiB of
gRPC receive capacity for control RPCs. The Configure YAML limit is 1 MiB.

## Waiting-only bounds and retained state

These either bound only the waiter (not the work), retain durable state without an automatic retention path, or apply a configured cache-style degradation to non-durable state.

| Item | Current behavior | Operator consequence |
| --- | --- | --- |
| Secure-session memory store | The byte budget counts transcript, audit and attempt row storage and payloads across all sessions, including attempt accounting. Evicting an idle session invalidates its resume token and reclaims its evidence budget. Secret Guard has a dedicated quarantine audit slot per session. It stores a SHA-256 digest for any turn ID, reason code, or event ID over 256 bytes. Configured control-plane recording can continue at the local evidence caps. `resume_window` only bounds resume eligibility. | Tune the three caps for session lifetime and expected evidence volume. Changes require a restart. Size the container for other heap use and transient allocations. Evictions and local evidence rejections emit warnings at powers of two. With Prometheus enabled, `aip_secure_session_memory_sessions_evicted_total` and `aip_secure_session_memory_items_rejected_total` track all events. |
| Secure-session durable stores | No automatic retention job exists for SQLite or PostgreSQL. Sessions, transcripts, usage, attempts and audit rows accumulate until an operator curates them. `resume_window` does not delete rows. | **Operator database-curation duty:** define and run a retention job outside the proxy. Delete expired `aip_secure_sessions` parent rows according to the schema's `ON DELETE CASCADE` child relationships, after verifying foreign-key enforcement and taking the normal backup/maintenance precautions. A durable store provides restart recovery, not automatic retention. |
| Generation pins | Keyed by terminal-work ID until recovery reaches a terminal state; no numeric cap. A request keeps its live generation reference until both its provider and concurrency obligations complete or transfer to confirmed recovery ownership. The reconciler can confirm that transfer after the request ends if either appending or promoting the intent was uncertain. | A process-owned worker retries failed individual-lease releases after the request ends. It clears its ownership on successful release or when the provider confirms that the exact lease is released or expired. Missing or unknown status and a locally elapsed TTL are not proof. This queue is in memory, with no numeric cap or replay after restart. Unresolved obligations can keep a generation retained. Drained inactive generations are pruned on the next publication. If a lease query is still running when the host shutdown deadline expires, process services stay open and a later shutdown can retry the drain. |
| `server.max_pending_wire_events` | `0` means the adapter's pending queue is unbounded. | Set a positive value on production profiles whose adapters can emit several events per wire chunk. |
| Keepalive producer | A non-cooperative producer may outlive the 5s `cancelDrainGrace`; the graceful-cancel waiter returns `ctx.Err()`. | A contained panic in the producer does not risk the process; a producer that never returns still costs one goroutine and its transport. |
| B-leg cancel/close | Cancel budget plus a close grace; an abandoned cleanup returns `ErrCleanupAbandoned` and the close continues in the background. | Cleanup is bounded, and an abandoned cleanup continues in the background. A provider that never returns from `Cancel`/`Close` keeps a goroutine and its transport until it returns or the process restarts. |
| Concurrency lease slots | A caller canceled while its store admission is in flight can still receive an allow; the slot is released when the caller releases it, or reclaimed by lease expiry (`lease_ttl`, default 60s). | Cancellation bursts can hold generation capacity for up to one lease TTL. |
| Routing affinity | Process-local memory only, no eviction or cross-replica view. | Stale bindings live until overwritten or the process exits; a removed backend is filtered by the active generation, not by affinity eviction. |

### Optional usage analytics

Set the startup option to defer best-effort usage analytics through the process-owned queue.

```yaml
control_plane:
  enabled: true
  recording_policy: best_effort
  async_optional_usage: true
```

The omitted or false setting keeps synchronous usage recording. The service becomes active only when control-plane recording is available. Changing the setting requires a restart. With the option configured, changing control-plane enablement also requires a restart. Startup and reload reject the option when the effective policy requires pre-work usage recording. Mandatory evidence, audit, authoritative metering and billing keep their existing paths.

The service holds up to 16 events including the append in flight, with at most 64 KiB of independently owned variable payload per event and 1 MiB of variable payload in total. Bounded event structures and collection bookkeeping are additional. The queue refuses new work at its bounds and makes one FIFO attempt per admitted event. Reports may lag or omit events, and request completion carries no durable-delivery acknowledgement.

Read the recording degradation status, the `aip_optional_usage_unattempted_loss_total` counter when metrics are enabled, and the `optional_usage_unattempted_loss` warning when that sink is enabled. Its safe cumulative reasons are `closed`, `queue_full`, `event_too_large`, `invalid_evidence` and `drain_cutoff`. An append that begins and fails stays an attempted recording failure.

An append has a five-second deadline. The first process drain closes admission and fixes the cutoff at the earlier of the host deadline and six seconds after drain begins. Unattempted entries at cutoff are counted once. The host leaves dependencies open when the append worker or warning reporter cannot join. After they release, retry shutdown against the same closed queue and cutoff.

## Residual risk register

Each row names the owner, the bound or metric that limits it, the test that would catch a regression, the verified gap, and where the fix or the accepted limitation lives. The table distinguishes containment that **landed** from containment that is still **open**, because a register that mixes them ages into a false claim as soon as a leaf merges.

### Delivered containment

Verified in source at this revision, not from the closing issue. Each row keeps its residual limit, because containment is not termination.

| Owner | Guard site | What it now guarantees | Residual limit |
| --- | --- | --- | --- |
| Canonical and wire holdalive producer | `internal/plugins/frontends/holdalive/wait.go`: `safety.CallValue`/`safety.Call` around the producer and its diagnostics | A producer panic becomes a classified error instead of a process end; the disposer stays guarded | A producer that ignores its context outlives the 5s `cancelDrainGrace` |
| B-leg cancel/close | `internal/core/leglifecycle/coordinator.go` boundaries `b_leg_cleanup`, `b_leg_cancel`, `b_leg_close` | A panic in cancel or close becomes a classified error; the sibling legs still finish | A provider that never returns still holds its goroutine and transport; timeouts bound waiters only |
| WebSocket session workers | `internal/plugins/frontends/openresponses/websocket_session.go`: `safety.Call` around turn, close frame, continuation close, age error | Session-owned workers are isolated and the transport release is confirmed once per session | If every close and the abort deadline fail, joining the pumps can wait for the configured idle timeout; an unconfirmed release is logged |
| Connector host and gRPC pumps | `internal/infra/backendplugins` host boundaries; `pkg/aipsdk/backendplugin/host/session.go` | A connector's own process crashing or a pump panicking cannot take the host down with it | An external process that ignores termination stays until the OS reaps it |
| Backend construction and model inventory discovery | `internal/infra/runtimebundle` build/inventory boundaries | A panic while constructing a backend or loading inventory fails that candidate rather than the reload | No automatic retry; the operator triggers reload again |
| Committed HTTP response after a handler panic | `internal/stdhttp/recovery.go`: committed responses use `http.ErrAbortHandler` | A panic after commitment aborts the transport instead of looking like a clean EOF; the abort is not logged as a crash | The client sees a broken stream, which it must retry; no second status can be sent |
| Auxiliary scheduler finish/expiry/pins | `internal/core/auxreq/background.go`: `terminalize`, `expire`, `releasePinSafely` | Worker completion, queue expiry and shutdown drain publish exactly one terminal state and release the pin through a guarded path | The scheduler has no bound on simultaneously expiring jobs |
| Terminal-work processor | `internal/core/terminalwork/app/processor.go` and durable store boundaries | A panicking invoke or store transition cannot stop the processor from advancing the backlog | No shipped command injects a recovery store, so cross-restart recovery is still unavailable out of the box |
| Proxy-memory capture, extraction and settlement | `internal/plugins/features/proxymemory` worker, claim, transaction and settlement boundaries | A panic on claim, extraction or settlement rolls back and advances instead of starving the queue | Drop counters, not lossless delivery: a full writer queue still drops with a counted event |
| Generation publish/retire | `internal/core/snapshotgen` publication plus `pruneRetainedLocked`; lifecycle handoff tests | A pinned generation survives concurrent publication unmodified, and drained generations are pruned so the lookup registry no longer grows per publication | Concurrent `MarkUnusable` against publish is not a supported path |
| Parallel-race terminal decision and loser cleanup | `internal/core/runtime/parallel_race.go` | The coordinator publishes the decision, and each losing arm attempts its own terminal cleanup. A cleanup panic stays within that candidate. | Existing attempt and cleanup deadlines apply. |
| Request lease heartbeat | `internal/core/runtime/lease_heartbeat.go` | A failed renewal cancels the affected work and retains fail-closed cleanup ownership through release or recovery. | The existing lease and cleanup budgets bound the caller wait. |
| Keepwarm renewal | `internal/plugins/features/keepwarm` scheduler, renewal, completion and release boundaries | A panic stays within the scheduler or job. Failed completion retires the matching claim and releases handles it still owns | 1,024 targets, 4 concurrent renewals and 6 refreshes by default. Scheduler retry backs off from 0.5s to 30s. See [accounting reconciliation](#keepwarm-accounting-reconciliation) |

### Bounded secure-session retention

The memory store protects in-flight turns from eviction. It reserves capacity before control-plane approval, allowing unrelated resumes to proceed during recording. The memory-store and runtime lifecycle tests exercise session admission, idle eviction, resume, and the row and aggregate evidence-byte limits. SQLite and PostgreSQL retention remains an operator responsibility as described above.

### Open containment gaps

| Risk / owner | Bound or metric | Existing evidence | Verified gap | Disposition |
| --- | --- | --- | --- | --- |
| Runtime throw, native fault, OOM kill, deadlock | None in-process | Failure mode verified by code inspection (`recover` semantics) | No containment is possible | Accepted limitation, documented above; supervisor restart |
| Concurrency admission slot cancellation | Lease TTL (60s default) | `TestMaxActiveLimiter_CancelDuringStoreAdmissionHoldsSlotUntilRelease` pins it deterministically | Cancel-during-store-admission holds capacity until the caller releases or the lease expires; the limiter does not re-read the context after the store answers | Accepted limitation (TTL-bounded), pinned by a test instead of prose |
| Readiness as a traffic gate | `posture.may_serve_strict` in the report | `internal/core/controlplane` tests | No request-path enforcement; the route returns `200` when degraded | Accepted limitation; use an external prober |
| Liveness during drain | `/healthz` static | Mount tests | Health does not report draining | Accepted limitation; rely on the drain timeout and supervisor |
| Affinity / session-route binding | Process-local memory store | `internal/core/affinity/memorystore` round-trip test | No cross-replica affinity; concurrent invalidation is not asserted | Accepted limitation for multi-replica; covered by the deployment matrix above |

The architecture gate reads production Go syntax across platform tags and nested connectors. It recognizes inline `safety.Call` boundaries that return errors to an errgroup. A callback with a separate reporting or terminal-delivery path requires site review. It checks references to supported launch and exit APIs where a function or method value is taken, so aliases require review at their source. It conservatively flags selectors named `Go`, `TryGo`, `DoChan`, and `Fatal*` with an exemption for standard testing receivers. A reviewed exception identifies a single site, its owner, and its terminal or cleanup behavior. Review still owns callback semantics, cleanup, and any new execution APIs.

Run `go test ./internal/archtest -run TestCrashSafety -count=1` to verify that there are zero pending sites. The check reconciles each reviewed exception against its exact launch statement and any statically resolved named callback in the same package. The check covers HTTP shutdown callbacks registered with `RegisterOnShutdown`.

## Automated concurrency evidence for shared-state owners

Which bound rests on a machine-checked test and which rests on inspection, so the difference is visible instead of implied.

**Race lanes** (the upstream project runs these nightly; the package selection lives with its delivery tooling):

| Lane | Scope | Schedule |
| --- | --- | --- |
| `broad` | Root-module packages from `go list ./...`, except `internal/archtest` and its subpackages and `internal/core/runtime`. Covers generation and pin state, secure sessions, auxiliary scheduling, leg lifecycle, terminal work, streams, keepwarm, proxy memory, frontends and `stdhttp`. | Daily |
| `runtime` | `internal/core/runtime` alone (lease heartbeat, parallel race), isolated so it keeps the CPU budget | Daily |
| `architecture` | `internal/archtest` | Daily |

All lanes run with `-race -tags=precommit,integration,billingschema` (the exhaustive billing sweep lives behind its own `billingschema` tag). The `broad` lane also runs Tier-1 fuzz smoke.

Fuzz targets mostly cover parsers and decoders. Run a selected target with `go test <package> -run '^$' -fuzz '^TargetName$' -fuzztime=30s`. Of the shared-state owners reviewed here, lease capacity and ambiguous renewal targets check classification on isolated inputs (`FuzzLeaseSet_OccupiesCapacity`, `FuzzIsAmbiguousRenewError`). The terminal targets apply sequences to one local owner or work item per input (`FuzzOwner_CommandSequences`, `FuzzWorkItem_TransitionSequence`). Their evidence is sequential. Concurrent access to generation publish/retire, secure-session registries, auxiliary queue/pin state and stream keepalive relies on deterministic package tests where present and instrumentation in the `broad` race lane.

**Deterministic tests added while closing this work:** pinned-generation immutability and resolvability across a concurrent publication, drain pruning of retired generations, and cancellation landing inside a store admission — the last pins the lease-TTL limitation as executable behaviour rather than prose (`internal/core/snapshotgen/publisher_concurrency_test.go`, `publisher_retention_test.go`, `max_active_limiter_cancel_in_store_test.go`).

## Keepwarm accounting reconciliation

When a maintenance accounting observer is attached and a diagnostics shared
secret enables the protected replay endpoint, each renewal reserves one of 128
process-wide accounting slots before provider I/O. The slot is returned after
acknowledged delivery. Failed delivery retains the original operation and evidence,
even after generation retirement. When all slots are held, new optional renewals
are skipped (`accounting_capacity`). Foreground requests are unaffected. Without a
diagnostics shared secret, the proxy still attempts delivery and logs unconfirmed
operations without reserving or retaining replay slots.

A provider panic without evidence or a response with invalid evidence produces
an unavailable-usage record under the original operation ID, with token and cost
quantities absent.

Alert on a sustained nonzero `aip_prompt_cache_keepwarm_accounting_pending`
gauge and saturation of `aip_prompt_cache_keepwarm_accounting_capacity_utilization`
(0–1, including active reservations). Both gauges read the process store, not
one generation's counters, and have no labels.

Set a diagnostics shared secret to enable the keepwarm admin mount. GET
`/admin/keepwarm/reconciliation` lists up to 128 pending entries with only the
A-leg ID, operation ID, and disposition (`delivery_unconfirmed` or `usage_unknown`).
GET `/admin/keepwarm/reconciliation/<a-leg-id>` still lists an individual A-leg.
When the original sink is healthy, POST `{"operation_id":"<id>"}` to that A-leg
path for one delivery attempt. A `204` acknowledges the original payload and
frees the slot; a `503` leaves it pending. Discovery and replay work after a
generation reload. Replay does not call the provider; the durable maintenance
store deduplicates identical evidence.

An acknowledgment for `usage_unknown` confirms delivery of the original
unavailable evidence. Append a resolution backed by confirmed provider cost
evidence, keep the operation ID for investigation, and leave the operation
unresolved if the provider evidence is ambiguous.

Pending slots are **in process**, not a durable outbox. Reconcile them before
restarting the process. A restart while the sink is unavailable loses the local
pending copy; use the logged operation ID and provider-side evidence for manual
investigation. There is no automatic panic replay or eviction.

Keepwarm requires provider controllers to make release idempotent for the same
handle. A stale renewal may return a handle whose newer owner already retired
it, triggering a second release invocation. Cleanup is best-effort; the release
worker does not retry a panic or error and does not retain released handles.

## Verification

- Deterministic concurrency tests for generation publish/retire and cancellation admission:
  `go test ./internal/core/snapshotgen/ -run 'TestPublisher_|TestMaxActiveLimiter_CancelDuringStoreAdmissionHoldsSlotUntilRelease' -count=1`
- Request ownership transfer and retirement:
  `go test ./internal/core/runtime/ -run 'TestRequestAuthority_.*(Handoff|BoundGeneration)' -count=1`
- Secure-session memory retention, LRU index cleanup, item-cap rejection and live resume:
  `go test ./internal/core/securesession/adapters/memory ./internal/core/securesession/app -run 'TestMemoryStore_(RetentionCap|ItemCap|DefaultRetention)|TestManager_MemoryRetention' -count=1`
- Race instrumentation comes from the upstream nightly strict race lane, never from a local run.
