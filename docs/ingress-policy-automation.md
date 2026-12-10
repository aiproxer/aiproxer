# Ingress policy automation

Source and maintenance-window administration is available in both editions on
the existing opt-in protected management listener
(`AIP_RELOAD_MANAGEMENT_ADDRESS`, and `AIP_RELOAD_MANAGEMENT_TOKEN` where
required). It is **not** a data-plane API. An attached management authorizer
authenticates global credentials too; delegated operators and data-plane
credentials have no automation authority. Existing non-browser,
cookie-independent authentication and no-store guards apply.

Definitions and effects are **process-local**: unrelated or failed reloads retain
them; restarting clears automation. This is neither durable nor fleet policy.
Optional durable **manual** IP blocks, identity/session blocks and backend
disables remain independent. Manual list/delete operations do not list/delete
automatic source effects; inspect sources separately.

## Routes

| Route | Methods |
| --- | --- |
| `/policy/automation` | GET status, lifetime, closed/degraded outcome and limits |
| `/policy/automation/sources` | GET bounded definitions and state |
| `/policy/automation/sources/{id}` | GET, PUT, DELETE one exact source |
| `/policy/automation/windows` | GET bounded window definitions and state |
| `/policy/automation/windows/{id}` | GET, PUT, DELETE one exact window |

Use a bounded safe ID (1–128 bytes, no separators/control characters or surrounding
whitespace). Credential-shaped identifiers are rejected before mutation or audit.
Selectors cannot use query parameters or escaped/ambiguous paths.
Bodies are at most 4096 bytes; unknown/duplicate fields and trailing JSON are refused.

```sh
curl --fail-with-body -H "Authorization: Bearer $AIP_RELOAD_MANAGEMENT_TOKEN" \
  -H 'Content-Type: application/json' -X PUT \
  --data '{"url":"https://feeds.example/reputation.txt","mode":"reputation","refresh_interval":"5m","max_stale":"30m"}' \
  http://127.0.0.1:8081/policy/automation/sources/example
```

PUT returns **202**, reporting actual pending/current state, not promised installation.
GET distinguishes pending, current, degraded and expired source states, including
absolute `fresh_until`, normalized `prefixes`, and safe actor. Status also reports
terminal `closed`/`outcome`. DELETE returns 204; absent items return 404. Invalid
requests return 400, source capacity 409, unavailable/terminal mutation 503, and
authentication/authorization retains 401/403. Accepted status can include source
URLs only in the authorized global response; audits never contain them.

At most eight HTTPS sources contribute at most 1024 distinct automatic prefixes.
Refresh is 1 minute–24 hours; maximum stale age is at least refresh and at most
24 hours. Feeds contain one literal IP/CIDR per line; blank lines and `#` comments
are allowed. Redirects, malformed/oversize candidates and capacity failures cannot
partially install or renew freshness. After stale-source removal is published,
its cached candidates and promotions are discarded; a backward clock adjustment
cannot restore them. A fresh acquisition can restore the source normally.
Acquisition is asynchronous and bounded;
admission reads the existing local IP-block projection without feed network I/O.
Manual restrictions, trusted forwarding, mapped-address normalization and hard
refusal precedence remain authoritative even with adaptive self-defense disabled.

## Country-conditioned hosts

Use `"mode":"geoip_hosts"` with `"countries":["CA","US"]` and
`"promotion_ttl":"10m"` in the same source definition. Configure an existing local
or managed GeoIP country database first; activation returns 503 without a ready
reader. Static country denial may remain disabled. No additional reader, updater
or ingress lookup is created by source automation.

Select 1–32 ISO-3166 alpha-2 country codes (trimmed, uppercased, sorted and
deduplicated); TTL must be positive and no greater than `max_stale`. Feeds in this
mode accept literal hosts only, including host-length CIDRs: any wider subnet
rejects the complete candidate. Only listed hosts whose known country matches are
promoted. Unlisted hosts in the same country are unaffected.

Country evaluation runs after acquisition and on the source's refresh cadence.
Failed acquisition can reevaluate still-fresh candidates but cannot extend
`fresh_until`. Each successful promotion ends at the earlier of its TTL deadline
and candidate freshness; GET includes effective `promotions` with absolute
`expires_at` deadlines. Unknown/error lookups create or renew nothing, retaining
prior promotions only to their existing deadlines. A known nonmatch, changed
selection, empty feed, deletion or expiry removes only that source's effect;
manual and other-source restrictions remain independent. Identical normalized
PUTs do not renew authority. Definitions/effects still clear on process restart.

## Combined admission maintenance

Window PUT returns **200** with evaluated state. For example:

```json
{"start":"2027-01-01T01:00:00Z","end":"2027-01-01T02:00:00Z","identities":[{"kind":"credential","id":"key-id","tenant":"tenant-id","department":"dept-id"}],"sessions":[{"id":"session-id","tenant":"tenant-id"}],"backends":["backend-id"]}
```

PUT this object at `/policy/automation/windows/maintenance`. UTC RFC3339 times
must satisfy start < end and duration <=720 hours. At least one target is required.
Identity kinds are `principal`, `credential`, `tenant`, and `department`; kinds
and IDs retain their original namespaces. Optional `tenant` and `department`
are genuine qualifiers, never ownership inferred from target strings. Department
requires tenant; explicit empty/null authorities are rejected. Credential-only
rules do not restrict sibling credentials. Idle/absent session targets preblock
later qualified admissions without inventing a live termination.

There are at most 32 definitions, 64 total targets per definition, and 256 distinct
full keys per identity/session/backend family **across all definitions**, including
future and expired windows. Automatic capacity is separate from manual capacity.
Rejected input/capacity/preparation does not partially install the candidate.
Window capacity returns 409; invalid targets/times return 400, missing items 404,
terminal/unavailable mutation 503, and delete 204. Source PUT remains 202.

Membership is start-inclusive/end-exclusive. End deadlines are installed in the
existing owners, so new admission stops being restricted at the absolute deadline
without waiting for delete. The process reevaluates wall-clock membership about
every second independently of feed I/O, including backward/forward clock steps.
Identical PUT does not renew or republish the window. Replacement/delete/end
remove only that contribution; manual rules and overlapping windows remain.
Already accepted A-legs, B-legs and streams drain normally; maintenance neither
cancels work nor changes breaker state, manual flags or durable revisions.

Window `applied` means **last-published intent**, not inventory presence or a
cross-family transaction. `status` reports scheduled, active, expired or degraded.
Status is deadline-accurate: an expired window reports `expired` (and
`applied: false`) as soon as its absolute end has passed, matching what the
admission owners enforce, without waiting for the next periodic reevaluation
or the inventory observation to catch up.
The separate `backends` status rows report `active`/`missing` from the existing
accepted-generation inventory observation; unavailable observation reports
`unavailable` (or `unobserved` when no matching active aggregate row exists), with
categorical `backend-unavailable` degradation for applied intent. Scheduled/expired
target applicability is `unobserved`: an absent active row cannot prove future
presence. Removed IDs become missing; reintroduced exact IDs are selected again
while the window is active. The observation occurs after mutation, is bounded to
two seconds and is not atomic with the preceding window snapshot. Independent
family swaps have bounded ordering skew, not cross-family/inventory/replica
transaction guarantees. Root status includes both source/window views and limits.

The existing `GET /backends` rows on the same management listener expose a
separate automatic-policy projection: `policy_excluded` reports whether an
active maintenance window currently excludes the backend, and
`policy_expires_at` carries that exclusion's absolute end. `admin_state` and
`reason` remain manual-owned; the dedicated `/policy/automation/windows` views
above are the per-window inventory projection.

Windows share source security and process-local lifetime: ordinary/failed reloads
retain them; restart clears them independently of optional durable manual state.
Global-only reads may expose target definitions. Audits contain safe frozen actor,
window/source ID and categorical outcomes, never raw bodies, feed URLs or errors.
