# Live call management

AIProxer optionally exposes a machine-readable live call view on the process management listener. It is separate from the data-plane listener, and it is disabled by default. There is no GUI.

Set `AIP_RELOAD_MANAGEMENT_ADDRESS` to an explicit listen address, for example `127.0.0.1:9090`. Multi-user or non-loopback addresses require a dedicated `AIP_RELOAD_MANAGEMENT_TOKEN` of at least 16 Unicode code points. A single-user loopback listener uses local trust when no token is configured. Do not expose the listener to untrusted networks. When a bearer is configured, send it in the `Authorization: Bearer ...` header, not in a URL. The existing reload/status routes use the same listener and credentials.

## GET /calls

Returns a JSON array of currently executing A-leg groups, with per-turn attribution and nested B-leg facts where a backend attempt exists. A turn can be `unbridged` before a bridge has been selected. B-leg states are `launching`, `opened` (including race contenders), and `bridged` (selected). Completed calls disappear; idle sessions and historic calls are not listed. A request pinned to an older generation remains visible while it executes.

Optional query parameters: `tenant`, `principal`, `department`, `client_ip`, `backend`, `model`, `state` (`unbridged` or `bridged`), `agent`, `credential`, `frontend`, and `limit` (1–500, default 100). `credential` matches the exact credential ID; `agent` and `frontend` accept `unknown` for unrecognized or missing attribution. Filters match exactly, AND together, and must match the same turn and, for backend/model, the same B-leg. The list contains matching turns and their current B-legs. Results are ordered by newest matching turn first, then A-leg ID. An empty result is `[]`; invalid or duplicate filters return HTTP 400.

The view includes known attribution IDs and the resolved client IP (according to `access.geoip.client_ip` trust rules). Unknown legacy attribution values are absent; the additive agent classification is explicitly `unknown` when unrecognized. The view does not include prompt or response content, request headers, resume secrets, or raw API credentials. The response is not cacheable.

## GET /calls/sessions

Groups the same bounded visibility projection into sessions. In addition to the `/calls` predicates (including `agent`, `credential`, and serving `frontend`), it accepts `view=active|recent|idle` (default `active`), `scope=local|cluster` (default `cluster` when cluster visibility is configured, else `local`), and one exact `a_leg_id`. `recent` adds retained completed observations (kept at most 10 minutes, at most 1,024 per process, exact terminal copy only); `idle` returns only known groups with no active execution across fresh, complete observed coverage. Observations with the same authoritative A-leg and admitted attribution group across source incarnations; the active sibling check runs before predicates. Missing or redacted required attribution remains isolated by source and observation identity, and is never idle. Stale or incomplete coverage cannot establish idleness.

The response envelope is `{scope, coverage, status, as_of, truncated, activity_unknown, instances, sessions}`. `coverage` is always an observed membership (`local` or `observed-instances`), never a claim of fleet completeness. `status` is `ok`, `partial` (truncation, unknown activity, or a non-fresh/degraded source), or `unavailable` (503, no usable snapshot). An explicit `scope=cluster` without cluster configuration returns 503 `cluster-not-configured`. Read filters share the `/calls` vocabulary exactly: same-observation AND, backend/model matched on the same B-leg, predicates applied before the limit (1–500, default 100), deterministic newest-first order, 4 KiB query cap, per-string 512-byte and control-character rejection with HTTP 400 on duplicates, empties, or unknown keys. The 32-slot shared visibility-read admission applies: excess concurrent session reads and watches are refused with 429 and `Retry-After: 2`.

For a delegated grant, authority is applied before grouping, activity, filtering and pagination. Foreign-only sources are not identified. Shared source revisions are withheld as `0` (redacted, not a tenant revision counter); global operators still receive the actual revisions. Foreign-only updates cannot trigger delegated watch replacements, while shared coverage/health changes remain visible.

Delegated turn `observation_id` values are positive, dense ordinals within each source's authorized bounded snapshot, ranked by original observation ID before ordinary filters, view selection, or page limits. Together with `source`, they distinguish observations (including otherwise unknown-attribution rows) within that snapshot; they do not expose the process-wide observation counter. The same authorized membership keeps the same ordinals, regardless of foreign counter gaps or input row order. Authorized membership changes, retention expiry, or bounded snapshot eviction can renumber surviving rows: these IDs are not persistent cross-snapshot handles or control selectors. Actual `a_leg_id`, B-leg IDs, source identity, and trusted session grouping remain unchanged. Global operators and internal replication retain the original numeric IDs and wire format.

## GET /calls/watch

A bounded server-sent-events stream of the same session projection on the same protected management listener (same authentication, browser-origin, and no-store policy; the data plane has no watch route). Native `EventSource` without bearer headers is unsupported: use a stock HTTP client that sends the `Authorization` header. There is no cookie authorization, no bearer token in the URL, and no CORS relaxation.

The first event is always `event: snapshot` with a connection-local `id: 1` and `"reset":true`, flushed before the handler completes. Later full-replacement snapshots (`reset:false`, increasing ids) are emitted at most every 2 seconds when the page OR the coverage/status changes; unchanged stretches send `: keepalive` comments at least every 10 seconds. `Last-Event-ID` is accepted but never replayed: every connection, including after a server restart, starts with a fresh reset from 1. A degraded cluster after establishment is reported as an honest `status:"unavailable"` envelope on the open stream, never as silent local data.

Transport bounds: one frame is at most 2 MiB total including framing; each frame write runs under its own write deadline (5 seconds, armed immediately before the write and cleared after success), independent of the listener's ordinary 60-second JSON `WriteTimeout`, which still applies to every non-watch response. A connection lives at most 5 minutes: the server emits a final `event: end` with `{"reason":"reconnect"}` while the deadline is still writable, then closes the stream — the client reconnects for a fresh reset. A slow reader is disconnected by the write deadline and releases its slot; disconnects, cancellation, and shutdown stop the stream promptly without affecting other watchers, inference, or publication. Writers without native response-controller deadline and flush support are rejected with 501 `watch-unsupported` before headers.

## Cluster visibility (live_visibility)

Set `live_visibility: {cluster_scope: production}` to aggregate bounded per-process snapshots from independent instances in the same configured namespace. The subtree is startup-only: omitted, null, or empty means explicitly local-only with no background worker, and any effective change requires a restart (a reload candidate carrying a scope change is rejected). A nonempty scope requires PostgreSQL continuity; an invalid scope (ASCII letters/digits/dot/underscore/hyphen, 1–128 chars, same grammar as identity-block scopes) or a missing schema is a safe startup failure, never a silent local fallback.

Presence and snapshot publish atomically per 2-second tick into at most 64 expiring slots, keyed by process incarnation with an increasing revision; an old owner or revision can never replace a newer slot owner. Sources are fresh (last seen within 6 seconds), stale (older, last-seen rows only, never presented as active or idle and marked unknown activity), or expired (15 seconds or an explicit stop, payload excluded while metadata remains visible up to 60 seconds). The API reports fresh/stale/expired per instance and `partial`/`unavailable` overall, and isolates namespaces: only the configured scope's observed members are ever shown. A stopped instance disappears from the projection once its expiry lands; restarting with the same scope rejoins as a new incarnation. Publication failures degrade visibility only and never change inference, reload, or control behavior.

## Watch lifetime, shutdown, and restart

Management shutdown marks watch admission terminal and cancels every admitted visibility read before the HTTP drain, so racing watches are refused (503) or admitted-then-terminated, and all admitted watch handlers are joined before Shutdown returns — including on the drain-error path: a failed drain force-interrupts only already-admitted visibility reads/writes through their listener-owned cancellation and native response write deadlines, then joins them before returning the original drain error, while ordinary management connections keep their retryable drain (no transport force-close). No admitted visibility handler survives into Host/storage close, and the error path stays retryable until a successful drain clears it for a fresh Start. A same-server restart after a clean shutdown installs a fresh watch incarnation: retired admission stays closed and old releases cannot affect the new incarnation. A failed listen installs no new state and stays retryable, and the standalone handler/mux keeps serving its own scope without a server.

## POST /calls/{a_leg_id}/terminate

Withdraws all currently active execution scopes for the specified A-leg. Send a JSON object such as `{"reason":"maintenance"}`. The body is limited to 4 KiB and the optional reason to 256 bytes. The same management authentication and browser protections apply; the endpoint is not mounted on the data plane.

- `200 OK`: withdrawal accepted and registered upstream cleanup completed.
- `202 Accepted`: withdrawal accepted but cleanup is incomplete or could not be confirmed, including an in-flight upstream open whose late-return cleanup remains with the opening attempt. Withdrawal is not rolled back.
- `404 Not Found`: the A-leg is unknown or has no active execution eligible for withdrawal. No future call is reserved or canceled by this lookup.

An accepted result reports `a_leg_ids`, `b_leg_ids`, `scopes` (the number of withdrawn execution scopes), and `partial`. IDs are captured at acceptance, before upstream cleanup. Withdrawal stops new launches for those current scopes and does not depend on the management connection staying open. A later call with the same A-leg ID is not blocked by this operation.

Connected clients receive the fixed message `call terminated by operator`: HTTP 500 JSON if final response headers have not committed, otherwise a protocol-specific error terminal (Chat error envelope, Responses `response.failed` with `server_error`, Anthropic `event: error`). No successful completion marker is emitted. Existing client-authorized cancellation remains separate. The operator's reason is never sent to providers or downstream clients; the management audit records a reason category rather than free-form text, fixed actor/auth mode, bounded IDs and accepted/missing/partial outcome through configured logging.

A delegated grant withdraws only its authorized observations on that A-leg: the request is intersected as A-leg ID AND grant AND caller attribution under the lifecycle locks, never through the shared lineage unit, so a foreign sibling on the same A-leg keeps running. An unknown, foreign, or absent target returns the same nondisclosing 404. A body with `"block_session":true` additionally authorizes the session-block operation against the same frozen actor/scope before persistence; both its withdrawal and future-admission rule use that scope.

## POST /calls/{a_leg_id}/b-legs/{b_leg_id}/terminate

Withdraws only the exact current B-leg shown by `GET /calls`, not its A-leg or sibling executions. For example:

```sh
curl -X POST http://127.0.0.1:9090/calls/a_ID/b-legs/b_ID/terminate \
  -H "Authorization: Bearer $AIP_RELOAD_MANAGEMENT_TOKEN" \
  -H 'Content-Type: application/json' --data '{"reason":"maintenance"}'
```

Replace both IDs with live inventory values. The protected management-only route accepts one reason-only JSON object (`{}` is valid), at most 4 KiB, with an optional reason of at most 256 bytes. Queries, unknown or duplicate fields, nulls, trailing documents, `block_session` and `ttl` are rejected before mutation. The reason is never forwarded to providers or clients; audit retains only its category and accepted target IDs. Responses are `no-store`.

- `200`: accepted with completed cleanup.
- `202`: accepted with incomplete bounded cleanup, including an unresolved open; acceptance is not undone by cleanup failure or management disconnection.
- `404`: absent, ended or wrong-A-leg target; no arbitrary path IDs are echoed or reserved for future work.
- `503`: the operation failed before acceptance.

The dedicated result is `{"a_leg_id":"a_ID","b_leg_id":"b_ID","accepted":true,"partial":false}`, not an execution `scopes` count. Withdrawing a race contender prevents that attempt from winning but permits surviving contenders and ordinary pre-output recovery, including withdrawal during stream assembly. Once normal completion is accepted, selected termination reports a miss even if cleanup is still running. Withdrawing the selected bridge ends only its execution through the existing fixed `call terminated by operator` failure path, retaining emitted content and available usage evidence without a successful finish, transparent retry or terminal-provider continuation. Unmatched same-A-leg siblings and later lineage turns remain usable. This is a process-local current-attempt action, not an admission block or durable/fleet cancellation; configuring durable blocks does not change its lifetime.

## Bulk termination

`POST /calls/terminate` accepts the original exact inventory filters (`tenant`, `principal`, `department`, `client_ip`, `backend`, `model`, `state`), not the additive read-only selectors, and a reason-only JSON body (`{}` is valid), with the existing 4 KiB body and 256-byte reason bounds. Duplicate, unknown, malformed filters and display `limit` are rejected before withdrawal. Omitting filters deliberately selects all current executions; inventory pagination never limits the action.

Filters match together on one current execution, including backend/model on the same B-leg. Matching happens at withdrawal acceptance, not from stale listed A-leg IDs. Unmatched siblings sharing an A-leg keep running. Success returns 200 with accepted IDs/counts, incomplete bounded cleanup returns 202, and no match returns 404 without reserving future work. Management disconnection does not undo accepted withdrawal; the fixed failure terminal and safe bounded audit are the same as exact termination. This action never installs an admission block.

A delegated grant additionally intersects every caller filter with its frozen grant on the same original observation, so forged tenant/principal filters or cross-B-leg conjunctions outside authority are misses. Selected B-leg withdrawal resolves the actual owner of that B-leg and validates the grant against the owner's own facts atomically; a foreign-owned or ambiguously owned B-leg returns the nondisclosing 404 without canceling anything.

## Trusted identity blocks

- `GET /blocks/principals` lists active rules, ordered by kind and ID, including optional `expires_at` and reason.
- `PUT /blocks/principals/{id}` installs or replaces a rule. `kind` is `principal`, `credential`, `tenant` or `department`; IDs are exact safe trusted attribution identifiers, not bearer keys or display names. Example body: `{"kind":"tenant","reason":"investigation","ttl":"30m","terminate_live":false}`.
- `GET /blocks/principals/{id}?kind=credential` reads one exact rule; DELETE removes it (404 if absent).
- Qualified rows carry `qualifier` and opaque `rule_handle`. One optional `rule_handle` query on item GET/DELETE selects that complete key, consistent with path ID/kind and contained by the authenticated grant. Without it, global callers address the global rule and delegates their exact grant namespace; no operation removes every owner sharing an ID. Global rows omit qualifier/handle. Lists expose only contained rules; tenant-wide grants contain their department rules, department grants never contain broader/global rules. Malformed, duplicate or unknown selectors return fixed 400; valid out-of-scope and absent rules share 404.

Omitting `ttl` makes the rule indefinite; specifying it requires a positive duration of at most `720h`. The maximum JSON body is 4 KiB, the ID and reason are limited to 256 bytes each, and all four kinds share one maximum of 4,096 live identity rules. Invalid input returns 400; a full set returns 409 (`block-capacity`). Expired rules do not count toward capacity. No active rule is evicted. Never put secrets in IDs or reasons.

Without `admin_blocks`, rules are process-local: a successful configuration reload preserves them; a restart clears them. Denials occur after successful authentication and before routing, with a generic 403, including subsequent turns on an already upgraded Responses WebSocket. They do not count as failed authentication for adaptive ingress defense. A credential rule does not affect sibling credentials for the same principal. Requests already past admission may continue unless selected for live termination. With `terminate_live`, the rule is published before cancellation selection; incomplete termination does not undo the rule. Mutation outcomes are logged, and repeated refusal logs are rate limited.

Tenant and department rules match only known authoritative scope dimensions, never arbitrary client headers or unmapped claims. A legacy global department rule deliberately covers that exact department ID across tenants. A delegated rule additionally requires the authenticated tenant and optional department; the target ID never assigns ownership or changes its namespace. Each kind is independent; deleting a tenant rule leaves same-ID principal, credential and department rules intact. Direct rule creation may target a valid currently absent attribution ID to control future admissions; only termination requires a current target.

With `admin_blocks`, these kinds reuse durable identity snapshots, absolute expiry and restart hydration. **Upgrade every process sharing the identity scope before the first tenant/department rule write**: older readers reject unfamiliar kinds, so mixed-version convergence is not supported. Failed or uncertain commits return 503 without local fallback or immediate live cancellation. Later reconciliation applies restrictions but never replays live termination.

## Source IP blocks

The management listener supports `GET /blocks/ips` to list active rules, `PUT /blocks/ips/{addr-or-cidr}` to add or replace a rule, and `DELETE /blocks/ips/{addr-or-cidr}` to remove it (204 on removal, 404 when absent). Percent-encode the CIDR slash so the key occupies one path segment, for example `/blocks/ips/192.0.2.0%2F24` or `/blocks/ips/2001:db8::%2F64`. Exact addresses normalize to `/32` or `/128`; IPv4-mapped IPv6 addresses normalize to IPv4. CIDRs are masked; overlapping rules remain independent.

PUT accepts a JSON object, for example `{"ttl":"30m","reason":"operator investigation"}`. TTL is a positive duration up to 720h; omit it for an indefinite block. A replacement resets expiry. Reasons are limited to 256 bytes without control characters and are not returned to clients. Bodies are limited to 4 KiB and at most 4,096 active rules are retained; capacity exhaustion returns 409 without evicting an existing rule. The response and GET list contain the canonical `prefix` and `expires_at` when finite. With `"terminate_live":true`, PUT instead returns `{"rule":{...},"termination":{...},"outcome":"installed"}`; the rule stays installed even if withdrawal is unavailable or incomplete, reported as `"installed-termination-incomplete"`. Read `outcome` as well as `termination.partial`: when no terminator is available, no execution result was obtained.

Rules take effect immediately, including when adaptive self-defense is disabled. Matching HTTP requests and new WebSocket upgrades receive a generic 403 before authentication. Fixed GeoIP denials keep precedence. The gate uses the current generation's trusted client-IP resolution; with active blocks, an unresolvable source is also refused. Management access is unaffected. Rules survive configuration reloads; without `admin_blocks`, they are process-local and cleared on restart. Frames on an already-upgraded WebSocket do not cross the IP gate; installing a rule does not close that socket.

## GET /backends

Returns the configured backend instance IDs from the active generation, sorted by ID. Each row has `id`, `admin_state` (`enabled` or `disabled`), optional `reason`, and `breaker_excluded_model_keys` (sorted `backend:model` keys). The breaker exclusions are independent of admin state; the list is not a health probe.

## PUT /backends/{id}/disable and /backends/{id}/enable

Disabling an instance excludes all its models, including discovered models, before sticky, weighted, and parallel selection. New attempt admissions skip the disabled instance without counting a provider failure. Already admitted operations drain normally. An optional JSON body can supply a `reason` (at most 256 bytes; do not include credentials or other secrets). Enabling removes only the admin override, not any breaker exclusion. Unknown IDs return HTTP 404. If every candidate is excluded, the existing no-eligible-candidate error applies.

Without `backend_overrides`, overrides are process-local, survive successful reloads for IDs that remain present, and clear on restart; startup logs the absent durability. To persist and share them, configure durable continuity (SQLite or PostgreSQL) and `backend_overrides: {scope: production-inference, instance_id: proxy-slot-01}`. The scope is an explicit sharing domain; the instance ID is startup-fixed, stable across restarts and unique among simultaneously running instances. Instances may have different inventories. Changing either identity requires restart and intentional enrollment, not an ordinary reload.

Durable mutations commit and apply locally before success. Missing local IDs still return 404; unavailable or uncertain durable writes return 503 (`admin-state-unavailable`), never a local-only fallback. Startup fails if configured schema/state is unavailable, and hydrates before serving. Direct PostgreSQL auto-migrate uses a capped admin handle; transaction-pool/verify-only deployments must pre-migrate the `backend-overrides` component through the existing database migration command on a direct DSN. One process worker polls each second with two-second operation deadlines. Normally changes converge within two seconds; outages retain last-known local enforcement, log degradation and recover automatically. Admission performs no database I/O. Propagation does not terminate remote calls or change breaker exclusions.

A successful publication removing an ID retires only this instance's accepted incarnation; re-adding starts enabled, while another instance's valid disable survives. A first-time joining instance inherits a currently live shared disable; offline former members retain their valid state. A later disable reaches current eligible members. Restart with unchanged accepted membership preserves the disable. Rejected reloads change nothing. Lost publication acknowledgements retain the candidate/source barrier and resolve without another reload; durable acceptance is irrevocable even after a crash. Shutdown joins accepted writes and releases only process-local unresolved ownership, retaining the durable receipt for the next boot.

## GET /backends/exclusions and PUT /backends/exclusions

These protected management-only routes share the listener's authorization/browser guards and `no-store` responses. GET returns `{"durability":"durable","rules":[]}` when `backend_overrides` is configured, or `{"durability":"process-local","rules":[]}` otherwise (never a null rules list), sorted by scope and exact key. It lists only backend-model and factory rules; GET `/backends` remains the instance override/breaker view and does not summarize scoped eligibility.

PUT requires exactly one scope and an explicit boolean:

```json
{"backend":"a","model":"logical-model","disabled":true,"reason":"maintenance"}
```

```json
{"factory_kind":"custom-openai-legacy-compatible","disabled":false}
```

The body must be one JSON object, at most 4 KiB. No query, mixed scopes, unknown/duplicate fields, nulls or unsafe keys are accepted. Optional Content-Type must be `application/json`. Backend/kind keys are limited to 256 bytes, logical models to 512, and optional reason to 256; enable forbids the reason field even when empty. Reasons are not forwarded to providers/inference clients or included verbatim in audits. Success returns the same coherent list envelope. Unknown initial targets return 404, the combined 4,096 active model/factory-rule capacity returns 409, invalid input returns 400, and unavailable or uncertain durable writes/publication return 503 without local fallback. In durable mode, the capacity applies to the whole shared scope, including rules applicable only to other members.

Model scopes match the exact backend and resolved logical model, not native wire names, selector aliases, query parameters or timeout decorations. Pass-through models need not be catalogued. Factory scopes match the configured registration's effective FactoryKind (ID fallback if omitted), not a guessed vendor/credential family. Independent instance/model/kind restrictions union with breaker/recovery exclusions; enabling one layer never clears the others. All selection paths and delayed/replanned attempts check eligibility; a final fresh admission check after synchronous hooks/guards prevents never-started provider calls without recording a provider failure. Already admitted work drains; these routes do not terminate live calls.

Backend-model rules survive model disappearance while their backend remains, but successful backend removal retires their applicability and instance overrides on that member; re-add does not revive old decisions or erase another member's valid exclusion. Factory rules survive temporary absence and removal/re-add of every matching instance until explicitly enabled (or restart in unconfigured local mode); an absent retained kind can still be enabled. Rejected publications change neither policy nor membership. Pinned requests use their admitted generation's frozen factory mapping.

With `backend_overrides`, scoped rules use the same durable store, exact acceptance receipts and membership fences as instance controls: successful writes are applied before acknowledgement, unchanged backend membership survives restart, and factory rules survive even a restart with all matching instances absent. The existing worker polls each second for peer convergence; unavailable storage retains last-known enforcement and reports failed/uncertain writes as 503. It never falls back to local mutation or replays live termination. Upgrade every process sharing a backend scope and apply the additive `backend-overrides` migration before writing scoped rules; older readers cannot enforce the new scopes. Without `backend_overrides`, scoped rules are process-local and restart clears them. `admin_blocks` alone does not enable backend durability.

## Durable identity, IP and session blocks

Opt in using a stable sharing namespace over existing durable continuity persistence:

```yaml
continuity:
  store: sqlite
  sqlite_path: ./continuity.db
admin_blocks:
  scope: production-access
```

For multiple instances use the existing shared PostgreSQL continuity store and the
same block scope (1–128 ASCII letters/digits or `._-`). Different scopes are isolated.
Scope changes require restart and intentionally select a different namespace; they
do not migrate rules. Backend overrides are not included in this setting.

Startup prepares and reads all three block kinds before serving; any configured
store/schema/read failure fails startup. SQLite prepares its schema on the existing
continuity handle. Direct PostgreSQL auto-migrate uses a capped temporary admin
handle. Transaction-pool or verify-only deployments must prepare the
`admin-blocks` component using the existing database migration command over a
direct/admin DSN; runtime readiness is read-only. No second runtime pool is opened.

Successful mutations commit before acknowledgement and apply locally immediately.
One process-owned worker polls each second; normal shared-store convergence is
within two seconds when reads and application finish within the remaining
one-second slack. Each refresh has a two-second timeout. Admission uses local
state only. Poll failures retain the last applied restrictions (absolute expiry
still applies), log bounded degradation/recovery, and retry automatically. A failed
or uncertain mutation returns 503 `admin-state-unavailable` without local fallback
or live cancellation; an uncertain commit can subsequently appear through polling.
Propagation never cancels calls already running on another instance.
Omitting `admin_blocks` keeps local behavior and emits one startup warning.

## Session blocks

Use `POST /calls/{a_leg_id}/terminate` with `{"block_session":true,"ttl":"30m","reason":"runaway loop"}` to withdraw a live A-leg and block future turns resolving to that same authoritative lineage. Omit TTL for an indefinite block. The rule is installed atomically before cancellation; an initially unknown or already-ended target returns 404 and creates no rule. In durable mode, natural completion after live acceptance does not undo the committed block or turn the result into 404. Partial upstream cleanup does not remove the block. The reason is retained only as a safe category.

`GET /blocks/sessions` lists active blocks; `GET /blocks/sessions/{a_leg_id}` reads one and DELETE removes one. TTL and capacity limits are the same as principal blocks. Rules survive reload; without `admin_blocks`, they disappear on restart. A valid resume of a blocked secure session fails with a protocol-appropriate forbidden error; a fresh session from the same principal remains possible. This is loop control, not fraud prevention. A response-history reference that does not resolve to the same authoritative A-leg is not covered; use principal or IP blocks for broader controls.

## Delegated tenant administration

The open-source distribution has no delegated credentials: the protected
listener is authorized by its own bearer only. Organisational delegation is a
commercial add-on and is not part of this tree.
