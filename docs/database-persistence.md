# Database Persistence Configuration

This project lets operators choose persistence backends directly in `config/config.yaml`.
The settings below control continuity, secure sessions, and managed PostgreSQL pool tuning.

## Backend selection

Both store domains support the same backend names:

- `memory` - in-process, non-durable
- `sqlite` - local durable file-backed storage
- `postgres` - managed durable PostgreSQL storage

### Continuity

Use `continuity.store` to choose the continuity backend.

Relevant fields:

- `continuity.store`
- `continuity.in_memory` (legacy spelling of `store: memory`)
- `continuity.sqlite_path` when `store: sqlite`
- `continuity.postgres_dsn` when `store: postgres`

Behavior:

- `memory` preserves the existing in-memory behavior.
- `sqlite` preserves the existing local durable behavior.
- `postgres` uses the Bun-backed managed durable path.
- Unsupported values fail validation before startup.
- `continuity.postgres_dsn` is required for `postgres` and rejected for other backends.
- `continuity.in_memory: true` is the legacy spelling of `store: memory`. It may accompany an omitted `store` or an explicit `store: memory`. Paired with `store: sqlite` or `store: postgres` it fails validation before startup, because the process-local backing would otherwise silently replace the durable store. Remove `in_memory` or set `store: memory`.

### Secure sessions

Use `secure_session.store` to choose the secure-session backend.

Relevant fields:

- `secure_session.store`
- `secure_session.sqlite_path` when `store: sqlite`
- `secure_session.postgres_dsn` when `store: postgres`
- `secure_session.token_fingerprint_key` for durable stores
- `secure_session.audit_durability`
- `secure_session.stream_recording` (`boundary` default, or `per_delta`)

Behavior:

- `memory` keeps the existing non-durable secure-session behavior.
- `sqlite` preserves the existing local durable secure-session path.
- `postgres` uses the Bun-backed managed durable path.
- Durable audit is allowed only with `sqlite` or `postgres`.
- `secure_session.postgres_dsn` is required for `postgres` and rejected for other backends.
- Stream evidence granularity: `boundary` (default) records transcript/audit rows at turn, tool, error, usage, and finish boundaries carrying the accumulated content, so content deltas between boundaries create no rows and a turn holds far more history under the retention caps. Each boundary row re-carries the full accumulated snapshot, so a tool-heavy turn with large accumulated text charges roughly boundaries x snapshot against the evidence caps (e.g. 120 tool boundaries over a 32 KiB snapshot can exhaust a 1 MiB cap where per-delta recording of the identical stream retains ~100 KiB); the cap still bounds retention and the recorder surfaces the retention error rather than exceeding it. Text/reasoning/tool-argument deltas are never read by resume in either mode (resume uses session record fields; rows serve operator diagnostics only). A process kill mid-stream loses in-flight deltas since the last boundary in durable stores. `per_delta` keeps the historical one-row-pair-per-event recording for forensic opt-in. The setting is startup-only (restart-required) and immutable within a turn.

## Managed PostgreSQL pool tuning

The top-level `database` block applies pool tuning to managed PostgreSQL handles opened by this feature.

Relevant fields:

- `database.connection_mode` (managed PostgreSQL runtime stores only: `direct` or `transaction_pool`)
- `database.schema_mode` (managed PostgreSQL runtime stores only: `auto_migrate` or `verify_only`)
- `database.max_open_conns`
- `database.max_idle_conns`
- `database.conn_max_lifetime`
- `database.conn_max_idle_time`

Notes:

- When any managed path selects `store: postgres`, `database.max_open_conns` must be greater than zero (fail-closed; unlimited driver defaults are rejected).
- `connection_mode` and `schema_mode` configure the managed authority, concurrency, and metering runtime stores. Continuity in direct mode, secure-session, control-plane, and financial-ledger PostgreSQL paths retain their existing owning lifecycle. Continuity in transaction-pool mode requires a schema already prepared through a direct connection; startup verifies its migration history without applying migrations.
- `transaction_pool` requires `verify_only`; `transaction_pool` plus `auto_migrate` is rejected during validation.
- For the managed authority, concurrency, and metering stores sharing one registry pool, size `max_open_conns` for peak concurrent transactions; watch `aip_postgres_pool_in_use_connections` vs `aip_postgres_pool_max_open_connections` and wait rates.
- Other omitted or zero pool fields still use driver defaults.
- Duration values use Go duration strings such as `30m` or `90s`.
- Invalid or negative values fail validation before startup.

## Example

```yaml
database:
  max_open_conns: 8
  max_idle_conns: 2
  conn_max_lifetime: 30m
  conn_max_idle_time: 2m

continuity:
  store: postgres
  postgres_dsn: "postgres://user:pass@host:5432/continuity?sslmode=require"

secure_session:
  store: postgres
  postgres_dsn: "postgres://user:pass@host:5432/secure_session?sslmode=require"
  token_fingerprint_key: "replace-with-32+byte-secret----------------"
  audit_durability: durable
```

## Validation behavior

- Configuration fails fast for unsupported backends and missing DSNs.
- The proxy does not silently fall back to another backend if the selected durable store cannot open.
- Sample config comments in `config/config.yaml` mirror these fields.

## Checking database access

Validate the configuration before starting the proxy. Use a database account
with only the permissions required for the selected persistence components,
and take backups before upgrades. PostgreSQL must be reachable directly from
the proxy; transaction-pooling intermediaries are not supported for all
migration and advisory-lock operations.
