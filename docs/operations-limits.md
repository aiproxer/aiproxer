# Unrecoverable failures, resource limits, and supported deployment

This page is the operator-facing answer to three questions: what does the process survive, what must it run on, and what bounds the work it accepts. It records implemented behavior and links the owning code. Where a limit does not exist, it says so instead of implying protection.

It makes no throughput or capacity claim. Measured capacity, profiles and multi-user sizing belong to the scalability program (#2044); this page only quantifies the bounds that program's findings have to work within, and must be updated when one of them changes.

## Failure classes and what the process survives

| Failure class | Examples | What happens | Can the process continue? |
| --- | --- | --- | --- |
| Recoverable panic in an owned goroutine | nil dereference inside a request, attempt, stream reader, hook stage, worker callback | The boundary recovers, reports a classified error with a server-side sanitized stack, and gives the affected operation a truthful terminal outcome. Other streams and tenants keep running. | Yes, when the boundary is contained and no shared state was left half-updated |
| Go runtime throw | concurrent map write, map race inside the runtime, stack exhaustion, `Goexit` misuse | `recover` cannot intercept a runtime throw. The process terminates. | No |
| Native fault | segfault in cgo/SQLite/driver code, out-of-memory in a native allocator | The process terminates or the OS kills it. | No |
| OS kill / OOM killer / node loss | cgroup memory limit, `SIGKILL`, node eviction | The process terminates without draining. | No |
| Deadlock or non-cooperative goroutine | provider `Cancel`/`Close` that ignores its context, a stuck store call | Timeouts release the *waiter*; they cannot kill the goroutine. Capacity can stay consumed until the goroutine returns, the lease expires, or the process restarts. | Partially — degraded capacity, not recovery |

Isolation boundaries and their evidence: `internal/core/safety`, `internal/stdhttp/recovery.go`, `internal/core/runtime/panic_map.go`, `internal/core/stream`. Integrated multi-tenant certification is tracked in #2089; individual unguarded launch sites are tracked in the umbrella #2071.

**What restart and load balancing cannot do.** A supervisor restart, a rolling deployment or a load balancer moves new traffic; none of them preserves an active stream. Clients of a killed process see a broken stream (EOF or connection reset) and must retry. Durable stores (continuity, secure sessions, concurrency leases, usage authority, billing) survive a restart; memory-backed state does not. A request that was already mid-stream cannot be replayed transparently after output began — the proxy does not retry after the first downstream content event (see `.kiro/steering/routing-and-orchestration.md`).

**Supervision expectation.** Run the process under a supervisor that restarts on exit and distinguishes exit codes (below). Do not run more than one process against a single SQLite file, and do not treat a running process as proof that its dependencies are healthy: `/healthz` is liveness-only (see next section). Under memory pressure the process is killed rather than slowly degrading, because Go has no reliable pre-OOM admission; size the container for peak concurrent bodies, streams and sessions (bounds below) plus headroom.

## Supported deployment shape

One OS process is the supported serving and coordination unit. Each process owns its own generations, pins, reload coordinator, routing affinity, self-defense state and feature caches.

| State | Backends | Shared across replicas? |
| --- | --- | --- |
| Continuity / B2BUA A-legs | `memory` (default), `sqlite`, `postgres` | Only `postgres`: one logical database via `continuity.postgres_dsn`. `memory` and `sqlite` are per-process. |
| Secure sessions | `memory` (default when enabled), `sqlite`, `postgres` | Only `postgres`: one logical database. Memory retention is bounded by LRU session eviction plus a per-session item cap; durable stores still require operator curation (see retained state below). |
| Concurrency leases (admission) | `memory`, `sqlite`, `postgres` | `postgres` reports `distributed_strict` enforcement scope; `memory`/`sqlite` report `advisory_single_process` and must not be read as a cross-replica limit. |
| Usage authority / metering journal / control plane | `memory`, `sqlite`, `postgres` | Only `postgres` is distributed-strict capable; SQLite is a per-host file. |
| Proxy Memory | durable continuity required; own SQLite file or dedicated PostgreSQL pool | Only `postgres` on a shared logical database; SQLite is per-host. |
| Billing, rating, settlement (Enterprise) | PostgreSQL store, or SQLite plus spool | Activation requires an explicit operator declaration that no other process writes the store. Do not treat it as general multi-writer support. |
| Routing affinity (sticky backend) | `memory` only | **No.** Affinity is process-local. A sticky load balancer does not make it shared; there is no supported cross-replica affinity. |
| Generation, pins, reload coordinator, generation contexts | in process | **No.** A reload applies only to the process that received the trigger; each replica keeps its own active generation and in-flight pins. |
| Self-defense adaptive state, keepwarm epochs, prompt cache, model catalog runtime state, reasoning-output artifacts | in process | **No.** Restart-required; not replicated. |

**Multi-replica posture:** there is no distributed coordination, no cross-replica session affinity and no shared generation state. Sharing the PostgreSQL stores above lets replicas agree on durable records and strict concurrency limits; it does not merge their generations, reloads, pins or caches. Do not promise multi-replica stream continuity or coordinated reload without new evidence; no such evidence exists today.

Store selection and pool tuning are documented in [`database-persistence.md`](database-persistence.md). Enterprise operator guides are not duplicated in this tree; the OSS stubs [`dual-plane-readiness-alerts.md`](dual-plane-readiness-alerts.md) and [`dual-plane-migration-rollout.md`](dual-plane-migration-rollout.md) point at the Enterprise versions.

## Health, readiness, and degradation signals

**Liveness: `/healthz`.** Mounted only when `diagnostics.enabled` is true, at `diagnostics.health_path` (default `/healthz`). `GET` returns `200` with `{"status":"ok"}`; any other method returns `405`. It performs no dependency, store, readiness or drain check — it answers "is this process able to serve HTTP right now", nothing more. Shutdown does not flip it before the listener closes. Source: `internal/core/diag/health.go`, `internal/stdhttp/mount_diagnostics.go`.

**Readiness: `<control_plane.query.path_prefix>/readiness`.** This is a protected control-plane JSON route, not a probe endpoint. It is mounted only when the control plane is enabled and query exposure is configured, a non-empty `diagnostics.shared_secret` is set, and a query service is wired; otherwise the route is absent (404). A successful call returns HTTP `200` with `components[]`, `executable_generation` and `posture`; the aggregate state is in the body, so a Kubernetes/load-balancer probe must parse it, or use an external prober.

- Component states: `ready`, `degraded`, `unavailable`, `disabled`.
- Component IDs: `metering_journal`, `billing_spool`, `control_plane`, `usage_authority`, `concurrency_authority`, `request_coordinator`, `attempt_coordinator`, `usage_snapshot`, `concurrency_snapshot`, `rating_snapshot`, `executable_generation`, `secret_guard_quarantine`, `terminal_recovery`.
- `posture.state` is the worst non-disabled component state; `posture.may_serve_strict` is false when a `distributed_strict` component (a PostgreSQL-backed strict authority) is not ready. A memory/SQLite backing reports `advisory_single_process` and never claims strict distributed enforcement.
- Reason codes are bounded (`disabled`, `store_not_ready`, `backing_unavailable`, `recording_failure`, `query_failure`, `retention_failure`, `redaction_failure`, `pending_terminal_work`). Source: `pkg/aipsdk/controlplane/readiness_report.go`, `internal/core/controlplane/readiness_report.go`.

**Readiness is observational.** No production request path in this tree gates on `may_serve_strict` or `EconomicControlReady`; they are report fields for a human, a prober or an Enterprise composition. A degraded or unavailable component therefore does not itself refuse traffic — the operator or the enterprise policy layer decides.

**Other signals.** `aip_http_requests_total` / `aip_http_request_duration_seconds` (bounded `method`, `status_class`, `route_group` labels) expose 5xx shape; `aip_terminal_work_backlog` and `aip_terminal_work_oldest_age_seconds` expose recovery backlog *when a terminal-work processor is wired*; `aip_extension_stage_fail_open_skips_total`, `aip_secure_session_storage_unavailable_total`, `aip_secure_session_memory_sessions_evicted_total`, `aip_secure_session_memory_items_rejected_total` and the proxy-memory event counters expose explicit degradations. Panic diagnostics identify the boundary and operation and may include the panic type or a server-only stack. See the [panic containment contract](architecture.md#panic-containment-contract).

**Not signalled today:** a drain in progress, a drain that timed out, and per-rule admission saturation beyond HTTP status codes. Watch the shutdown exit code and the 429/503 ratio instead.

## Safe admission, drain, and shutdown

**Admission.** The built-in decode limiter is shared across runtime generations in the process. Decode admission (`server.max_concurrent_decodes`, `server.max_inflight_decode_bytes`) rejects with `429` and `Retry-After: 1` before backend I/O; a canceled or expired admission is `503`. With built-in canonical ingress and a proven raw-capture lifetime, the same byte budget also covers retained request-body buffers through decode and synchronous traffic emission, including canonical fallback. If a reservation fails before a body error is detected, `429` can precede an otherwise applicable `400` or `413`. Body errors already detected still take precedence, including an identity request whose declared length exceeds the body limit. With a tight byte budget, short chunked and gzip bodies can finish in the read buffer and reserve their actual size. Longer bodies can reserve available capacity up to the body limit early to reduce later growth. Accepted wire requests use the captured source and its separate spool accounting, without retaining a canonical body buffer.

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
| Request body | `server.max_request_body_bytes` | 8 MiB (`0` means the handler default) | `413` before decode |
| Decode concurrency | `server.max_concurrent_decodes` | 32 | `429` + `Retry-After: 1` |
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
| Ingress self-defense | `access.self_defense.adaptive.auth_failures`, `window`, `initial_quarantine`, `max_quarantine`, `state_ttl`, `max_entries` | 5 / 1m / 1m / 2h / 24h / 100,000 | Deterministic eviction; quarantine `429` for that source |
| OpenResponses WebSocket | `websocket.max_queued_turns`, `max_queued_bytes`, `max_message_bytes`, `max_connection_age`, `idle_timeout` | 1 turn / 8 MiB / 8 MiB / 60m / 5m | Read backpressure, graceful `413`/close, age or idle close |
| Auxiliary/compaction scheduler | feature config `worker.max_concurrency`, `worker.queue_capacity`, `result.max_count`, `result.ttl`, `extractor.timeout`, `result.max_bytes` | 2 / 16 / 16 / 2h / 8s / 4 MiB | `ErrQueueSaturated` (degrade, pin released), deadline cancel, `ErrResultTooLarge` |
| Terminal work processor | injected `ProductionOptions` claim TTL/limit/global/provider maxima/tick/renew | processor defaults 1m claim TTL, claim limit 1, global 1, per-provider 1, 1s tick; **no shipped command wires a store** (SDK seam only) | Claimed work waits on semaphores; retry 1s→30s; quarantine after retry exhaustion |
| Proxy Memory capture | code constants `capturePendingCap`, `captureQueueCap`, `captureWriteTimeout` | 1,024 pending turns / 256 write jobs / 5s | Expired-first eviction with a counted drop event; full queue drops the job and counts it |
| Keepwarm | `max_active_targets`, `max_concurrent_renewals`, `max_refreshes_per_idle_epoch`, `max_idle_duration` | 1,024 / 4 / 6 / 1h | Release of the warm target, refresh cap, epoch retirement |
| PostgreSQL pools | `database.max_open_conns`, `max_idle_conns`, `conn_max_lifetime`, `conn_max_idle_time` | no implicit defaults; `max_open_conns` required when a managed PostgreSQL store is enabled | Pool waits bound by request context; validation fails closed without it |

## Waiting-only bounds and retained state

These either bound only the waiter (not the work), retain durable state without an automatic retention path, or apply a configured cache-style degradation to non-durable state.

| Item | Current behavior | Operator consequence |
| --- | --- | --- |
| Secure-session memory store | The byte budget counts transcript, audit and attempt row storage and payloads across all sessions, including attempt accounting. Evicting an idle session invalidates its resume token and reclaims its evidence budget. Secret Guard has a dedicated quarantine audit slot per session. It stores a SHA-256 digest for any turn ID, reason code, or event ID over 256 bytes. Configured control-plane recording can continue at the local evidence caps. `resume_window` only bounds resume eligibility. | Tune the three caps for session lifetime and expected evidence volume. Changes require a restart. Size the container for other heap use and transient allocations. Evictions and local evidence rejections emit warnings at powers of two. With Prometheus enabled, `aip_secure_session_memory_sessions_evicted_total` and `aip_secure_session_memory_items_rejected_total` track all events. |
| Secure-session durable stores | No automatic retention job exists for SQLite or PostgreSQL. Sessions, transcripts, usage, attempts and audit rows accumulate until an operator curates them. `resume_window` does not delete rows. | **Operator database-curation duty:** define and run a retention job outside the proxy. Delete expired `aip_secure_sessions` parent rows according to the schema's `ON DELETE CASCADE` child relationships, after verifying foreign-key enforcement and taking the normal backup/maintenance precautions. A durable store provides restart recovery, not automatic retention. |
| Generation pins | Keyed by terminal-work ID until recovery reaches a terminal state; no numeric cap. A request keeps its live generation reference until both its provider and concurrency obligations complete or transfer to confirmed recovery ownership. The reconciler can confirm that transfer after the request ends if either appending or promoting the intent was uncertain. | A process-owned worker retries failed individual-lease releases after the request ends. It clears its ownership on successful release or when the provider confirms that the exact lease is released or expired. Missing or unknown status and a locally elapsed TTL are not proof. This queue is in memory, with no numeric cap or replay after restart. Unresolved obligations can keep a generation retained. Drained inactive generations are pruned on the next publication. If a lease query is still running when the host shutdown deadline expires, process services stay open and a later shutdown can retry the drain. |
| `server.max_pending_wire_events` | `0` means the adapter's pending queue is unbounded. | Set a positive value on production profiles whose adapters can emit several events per wire chunk. |
| Keepalive producer | A non-cooperative producer may outlive the 5s `cancelDrainGrace`; the graceful-cancel waiter returns `ctx.Err()`. | Panic containment landed (#2072), so abandonment no longer risks the process; a producer that never returns still costs one goroutine and its transport. |
| B-leg cancel/close | Cancel budget plus a close grace; an abandoned cleanup returns `ErrCleanupAbandoned` and the close continues in the background. | Containment landed (#2073). A provider that never returns from `Cancel`/`Close` keeps a goroutine and its transport until it returns or the process restarts. |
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
| Enterprise settlement, rating, spool and maintenance workers | `enterprise/internal/core/billing` and `enterprise/internal/compose` worker boundaries | A panicking financial worker is isolated per item; unrelated work proceeds and unsatisfied obligations stay visible | Unknown money outcomes remain recoverable obligations, never guessed or replayed blindly |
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
| Readiness as a traffic gate | `posture.may_serve_strict` in the report | `internal/core/controlplane` tests | No request-path enforcement; the route returns `200` when degraded | Accepted limitation; external prober or Enterprise policy layer |
| Liveness during drain | `/healthz` static | Mount tests | Health does not report draining | Accepted limitation; rely on the drain timeout and supervisor |
| Affinity / session-route binding | Process-local memory store | `internal/core/affinity/memorystore` round-trip test | No cross-replica affinity; concurrent invalidation is not asserted | Accepted limitation for multi-replica; covered by the deployment matrix above |

The architecture gate reads production Go syntax across platform tags, nested connectors, and the Enterprise tree when present. It recognizes inline `safety.Call` boundaries that return errors to an errgroup. A callback with a separate reporting or terminal-delivery path requires site review. It checks references to supported launch and exit APIs where a function or method value is taken, so aliases require review at their source. It conservatively flags selectors named `Go`, `TryGo`, `DoChan`, and `Fatal*` with an exemption for standard testing receivers. A reviewed exception identifies a single site, its owner, and its terminal or cleanup behavior. Review still owns callback semantics, cleanup, and any new execution APIs.

Run `bash scripts/check-crash-safety.sh -count=1` to verify that there are zero pending sites. The check reconciles each reviewed exception against its exact launch statement and any statically resolved named callback in the same package. The check covers HTTP shutdown callbacks registered with `RegisterOnShutdown`. The Enterprise checkout also loads the Enterprise policy.

## Automated concurrency evidence for shared-state owners

Which bound rests on a machine-checked test and which rests on inspection, so the difference is visible instead of implied.

**Race lanes** (`.github/workflows/race-fuzz-nightly.yml`, package selection in `scripts/race-check.sh`):

| Lane | Scope | Schedule |
| --- | --- | --- |
| `broad` | Root-module packages from `go list ./...`, except `internal/archtest` and its subpackages, `internal/core/runtime`, Enterprise core billing and the Enterprise billing store. Covers generation and pin state, secure sessions, auxiliary scheduling, leg lifecycle, terminal work, streams, keepwarm, proxy memory, frontends and `stdhttp`. | Daily in the public repository and scheduled weekly in the Enterprise repository |
| `runtime` | `internal/core/runtime` alone (lease heartbeat, parallel race), isolated so it keeps the CPU budget | daily in the public repository |
| `architecture` | `internal/archtest` | daily in the public repository |
| `billing`, `billingstore`, `support` | Enterprise settlement, rating and support agreement | weekly in the Enterprise repository |

All lanes run with `-race -tags=precommit,integration`. The workflow's `broad` lane also runs Tier-1 fuzz smoke. The Enterprise schedule omits the standalone `runtime` and `architecture` lanes. Enterprise Actions is currently unavailable, so use the public run's tested revision when citing its evidence.

The Tier-1 fuzz targets in `scripts/fuzz-targets.tsv` mostly cover parsers and decoders. Run them with `make test-fuzz`. Of the shared-state owners reviewed here, lease capacity and ambiguous renewal targets check classification on isolated inputs (`FuzzLeaseSet_OccupiesCapacity`, `FuzzIsAmbiguousRenewError`). The terminal targets apply sequences to one local owner or work item per input (`FuzzOwner_CommandSequences`, `FuzzWorkItem_TransitionSequence`). Their evidence is sequential. Concurrent access to generation publish/retire, secure-session registries, auxiliary queue/pin state and stream keepalive relies on deterministic package tests where present and instrumentation in the `broad` race lane.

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
unavailable evidence. Enterprise operators can use
`aipstd-enterprise maintenance-usage` to list these operations and append a
resolution backed by confirmed provider cost evidence (#2169). Keep the
operation ID for investigation and leave the operation unresolved if the
provider evidence is ambiguous.

Pending slots are **in process**, not a durable outbox. Reconcile them before
restarting the process. A restart while the sink is unavailable loses the local
pending copy; use the logged operation ID and provider-side evidence for manual
investigation. There is no automatic panic replay or eviction.

Keepwarm requires provider controllers to make release idempotent for the same
handle. A stale renewal may return a handle whose newer owner already retired
it, triggering a second release invocation. Cleanup is best-effort; the release
worker does not retry a panic or error and does not retain released handles.

## Relationship to the scalability program (#2044)

#2044 owns profiling, baseline measurement and the concrete contention fixes. This page owns the *limits* those measurements must respect and the operational consequences of each limit. Two rules keep the programs from duplicating each other:

- A #2044 child that changes a bound in the table above updates this page in the same change.
- This page never asserts a capacity tier. If a bound is removed or made configurable, that is a scalability or product decision with its own evidence, not a documentation change.

## Verification

- Deterministic concurrency tests for generation publish/retire and cancellation admission:
  `go test ./internal/core/snapshotgen/ -run 'TestPublisher_|TestMaxActiveLimiter_CancelDuringStoreAdmissionHoldsSlotUntilRelease' -count=1`
- Request ownership transfer and retirement:
  `go test ./internal/core/runtime/ -run 'TestRequestAuthority_.*(Handoff|BoundGeneration)' -count=1`
- Secure-session memory retention, LRU index cleanup, item-cap rejection and live resume:
  `go test ./internal/core/securesession/adapters/memory ./internal/core/securesession/app -run 'TestMemoryStore_(RetentionCap|ItemCap|DefaultRetention)|TestManager_MemoryRetention' -count=1`
- Policy and documentation checks: `go run ./tools/kiro/kirocheck` and `make dev-test-changed`.
- Race instrumentation comes from the nightly strict race lane (`.github/workflows/race-fuzz-nightly.yml`), never from a local run.
