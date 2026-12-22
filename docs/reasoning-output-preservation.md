# Reasoning Output Preservation

Standard-distribution default-on, catalog-gated multi-turn reasoning replay for AIProxer.

When a client later submits an assistant turn without reasoning that the proxy previously observed on the same authoritative session, this feature can restore uniquely missing reasoning onto a fresh candidate clone before backend open.

## Goals

- Capture bounded reasoning artifacts from final canonical assistant output after response hooks and completion gates.
- Match later assistant history by exact non-reasoning content only.
- Restore only unique `missing` reasoning at recorded positions; never overwrite client-supplied reasoning except a derivable lossy echo (below), which is replaced by the exact artifact on the per-candidate clone.
- Keep artifacts session-scoped, TTL/turn/byte bounded, process-local, and absent from ordinary observability.
- Hard `reasoning_replay`: unsupported dialects never silently downgrade. Policy `on_unrepresentable: reject` excludes the candidate; `log_skip` continues without restore (configured skip, not silent success).

## Non-goals (v1)

- Generating, reconstructing, summarizing, or evaluating unobserved reasoning.
- Fuzzy, semantic, embedding, or LLM-assisted matching.
- Cross-session, cross-principal, cross-plugin, or cross-replica restoration.
- Durable/distributed artifact storage.
- Making reasoning visible when a frontend/backend has no legal wire form.
- Retry/failover after first downstream content (existing runtime invariant unchanged).

## Enablement

Feature plugin id: `reasoning-output-preservation` (registered in `internal/standardplugins`).

On the standard `aipstd` / `runtimebundle.BuildHost` path, one enabled default row is injected when no matching features row is present (same composition pattern as `tool-call-repair`). The injected shape depends on the backends present: when eligible direct Codex backends (`openai-codex` with `native_context` enabled) exist, the row is the Codex companion config with per-backend rules; otherwise it is the generalized catalog-only config below, so standard non-Codex deployments get capture/restore too. Explicit opt-out: add a matching row with `enabled: false`, or omit `enabled` (plain-bool decode is false). Any matching instance id or factory kind suppresses injection and preserves the operator row (companion rules are appended for Codex backends only). When companion injection triggers (any eligible Codex backend present and no operator row), its `reject` policies and tighter store bounds are feature-wide and also govern non-Codex backends in that config; add an explicit feature row to pin different behavior for them. Custom/nonstandard composition roots that do not call `EnsureReasoningOutputPreservationInConfig` receive no injection. The feature is **not** a mandatory `StandardDistributionRequirements` entry.

When the feature is not constructed (explicit disabled / non-injected custom root), there is no store, attempt transform, stream observer, hashing, or feature telemetry (D12).

When `enabled: true`, YAML `action` is required: `observe` or `restore`. Capture and restore both require ResolveMatch eligibility; unmatched candidates are fully inactive for that request (no session/store reads, no event parse/buffer, no restore/mutation, no feature outcome telemetry).

### Exact standard injected defaults

When injection runs (no matching features row) and no Codex companion backends are present, the constructed row is the catalog-only config (capture eligibility comes from the built-in catalog; the store bounds are operator-configurable ceilings — capture above `max_reasoning_bytes_per_turn` skips capture, never truncates):

```yaml
- id: reasoning-output-preservation
  enabled: true
  config:
    action: restore
    use_builtin_catalog: true
    rules: []
    on_ambiguous: log_skip
    on_unrepresentable: log_skip
    on_state_error: log_skip
    state:
      ttl: 24h
      max_turns_per_session: 256
      max_reasoning_bytes_per_turn: 1048576
      max_session_bytes: 33554432
```

When eligible Codex companion backends are present and no row exists, the injected row instead keeps the Codex companion defaults: per-backend `codex-native-context-*` rules, `on_unrepresentable: reject` / `on_state_error: reject`, and tighter bounds (`max_turns_per_session: 16`, `max_reasoning_bytes_per_turn: 65536`, `max_session_bytes: 262144`).

Shipped `config/config.yaml` and root `config.yaml` carry an explicit enabled row with the tighter companion-style bounds (`reject` policies, 16 turns, 64KiB/turn, 256KiB/session); as an explicit operator row it is preserved verbatim until edited, and operators can set `enabled: false` cleanly for opt-out.

### Operator examples (config-validation dogfood)

These YAML files prove `check-config` / `routes` / `inventory` composition with a **local-stub** backend. They do **not** exercise live reasoning capture/restore end-to-end (stub text has no reasoning stream). Behavioral proofs: `TestPhase5_*` in `internal/core/runtime` and the isolation/privacy/telemetry tests in `internal/plugins/features/reasoningpreservation`.

| File | Action | Use |
|------|--------|-----|
| [`config/examples/reasoning-preservation-observe.yaml`](../config/examples/reasoning-preservation-observe.yaml) | `observe` | Config-validation: capture-capable wiring |
| [`config/examples/reasoning-preservation-restore.yaml`](../config/examples/reasoning-preservation-restore.yaml) | `restore` | Config-validation: restore-capable wiring |

Validate:

```bash
go run ./cmd/aipstd check-config --config config/examples/reasoning-preservation-observe.yaml
go run ./cmd/aipstd routes --config config/examples/reasoning-preservation-observe.yaml
go run ./cmd/aipstd inventory --config config/examples/reasoning-preservation-observe.yaml
go run ./cmd/aipstd check-config --config config/examples/reasoning-preservation-restore.yaml
go run ./cmd/aipstd routes --config config/examples/reasoning-preservation-restore.yaml
go run ./cmd/aipstd inventory --config config/examples/reasoning-preservation-restore.yaml
```

**`aipstd inventory`** (enabled): shows the feature instance and generic stage posture — `attempt_transform` / stream-observer participant IDs occupied. It does **not** print outcome aggregates or reasoning payloads.

**Feature `BuildSafeInventory` / telemetry API** (in-process): exposes fixed aggregate outcome counters (`observed`, `restored`, …) and config posture only — never payloads, anchors, signatures, opaque JSON, or session partition keys. When the feature is disabled/absent: no reasoning participants in CLI inventory and empty/disabled safe inventory.

## Configuration

| Field | Meaning |
|-------|---------|
| `action` | `observe` (capture only) or `restore` (capture + restore missing) |
| `use_builtin_catalog` | When true, built-in `compatible-auto.v2` OpenAI-compatible prefixes + automatic family matcher apply after explicit rules |
| `rules` | Explicit backend instance rules (`id`, `backend`, optional `model_keywords`, required `enabled`) |
| `on_ambiguous` | Must be `log_skip` (non-mutating) |
| `on_unrepresentable` | `reject` (exclude candidate) or `log_skip` |
| `on_state_error` | `reject` or `log_skip` |
| `state.ttl` | Artifact TTL |
| `state.max_turns_per_session` | Max artifacts per authoritative session |
| `state.max_reasoning_bytes_per_turn` | Per-turn reasoning payload bound |
| `state.max_session_bytes` | Per-session total reasoning byte bound |

### Rule / catalog precedence

1. Explicit rule with `model_keywords` matching the candidate model (`enabled: true` / `false`). Explicit keywords keep contains-semantics and may opt into models outside the automatic set (including GPT 5.6+).
2. Explicit backend-only rule (no keywords) for that backend instance id.
3. When `use_builtin_catalog: true`, shared automatic matcher (`internal/plugins/features/reasoningpreservation/reasoningreplay`, catalog id `compatible-auto.v2`): OpenAI-compatible backend prefixes plus boundary-aware families DeepSeek, Kimi, Moonshot (`moonshot` / `moonshotai`), GLM, MiMo, Qwen, HY3, MiniMax, and GPT 5.x through GPT 5.5 (numeric version parse; GPT 5.6+ / GPT 6+ / GPT 4.x excluded). Dot, dash, and underscore numeric minors share the ceiling (`gpt-5.6`, `gpt-5-6`, `gpt-5_6` excluded); named suffixes after major remain eligible (`gpt-5-mini`). Family tokens require a left boundary (start or non-alnum) and a right boundary (end or non-letter so digit/separator glue is allowed); letter continuation is rejected (false negatives preferred over incidental hits such as `deepseeker`, `qwentest`, `minimaximum`, `kimiko`).
4. Otherwise no match → no capture/restore and no feature outcome telemetry for that candidate.

Operator rules match exact backend instance ids. Built-in automatic eligibility is shared with OpenAI-compatible backend `CapabilityReasoningReplay` / replay-support resolution so catalog and caps cannot drift.

## Dialect matrix (v1)

| Dialect ID | Typical family | Notes |
|------------|----------------|-------|
| `openai.chat.reasoning_text.v1` | OpenAI-compatible chat / OpenRouter / local OpenAI-chat | Text-style historical reasoning |
| `openai.responses.reasoning_item.v1` | OpenAI Responses | Exact reasoning-item Opaque (`id`, `type`, `summary`, optional `content`, `encrypted_content` absent/null/value, optional `status`). No summary/text fallback. Neutral schema: `internal/plugins/protocols/openairesponsesitem`. Terminal carrier: `EventReasoningPart` / `Collected.ReasoningParts`. |
| `anthropic.thinking.v1` | Anthropic Messages | Thinking + signature; unsigned blocks are withheld per-call at Anthropic backend admission (explicit `log_skip` strip / `reject`) and refused by the encoder if they ever reach it, never sent upstream |
| `anthropic.redacted_thinking.v1` | Anthropic Messages | Redacted thinking blocks |
| `gemini.thought.v1` | Gemini generateContent | Thought text + `thoughtSignature` (Opaque carrier, JSON-string base64) |

Hard capability: `reasoning_replay`. Every restored dialect must be explicitly supported by the candidate; unsupported dialects follow `on_unrepresentable` (`reject` / `log_skip`). The plaintext reasoning bridge into eligible Chat backends is one of two conversions (with the exact-field openresponses→responses bridge): client-supplied Responses, OpenResponses, or Anthropic-thinking history is forwarded as chat `reasoning_content` text (summary, content, or text plaintext only; verbatim carriers outrank the derived text carrier). A part that also carries a signature or a non-null encrypted capsule is unbridgeable even beside plaintext: the capsule is never forwarded and the text does not cross silently. Capsule-only parts (encrypted-only, signature-only, redacted-thinking) are likewise unbridgeable — they are never converted and never cross dialects; a call carrying any of these withholds the bridged dialects and follows the same `reject` / `log_skip`. Stock Anthropic thinking blocks are always signed, so stock Anthropic history does not bridge; only unsigned thinking text does. Payload-free or whitespace-only reasoning parts carry no plaintext and follow the same unbridgeable path. Reasoning located where Chat has no `reasoning_content` slot (Instructions, tool-result parts, non-assistant message items) is unrepresentable in every dialect, native chat included: per-call support narrows to empty and the attempt follows `reject` / `log_skip` rather than dropping it silently. On a downgraded attempt the per-attempt strip removes all reasoning parts, so one unrepresentable part withholds bridged reasoning for the whole call. Proxy-restored placements follow the same rule per placement (slice 2b): a natively supported dialect inserts verbatim; a foreign plaintext-only placement from the three bridgeable dialects bridges into the chat dialect at insertion via the same shared converter (counted as the `text_bridged` outcome), bounded together with all other restored payload by the whole-call `MaxReasoningBytesPerCall` ceiling; capsule-bearing or capsule-only artifacts are unbridgeable and follow `on_unrepresentable`. The same applies to the exact-field bridge: on a Responses candidate an `openresponses.reasoning.v1` artifact restores converted by the execution converter, and an artifact it rejects (ID-less, signed, opaque-bearing) follows `on_unrepresentable` instead of failing the attempt mid-projection. Dialects a candidate declares only because its backend bridges them (Chat: Responses/OpenResponses/Anthropic thinking; Responses: OpenResponses) are not native support for restore or compression poll/selection: that declaration is evaluated on the client call (whose reasoning was stripped) and cannot vouch for a stored artifact. Gemini generateContent replays only its native `gemini.thought.v1` dialect; every other dialect remains unsupported there. The Gemini claim is narrowed per call: a `gemini.thought.v1` part whose signature carrier is malformed (non-JSON-string `Opaque`, or non-base64 carrier — including a malformed `Opaque` beside a valid `Signature`, which fails closed and never falls back) withholds the dialect claim so admission degrades it explicitly. User-turn signatures decode as canonical reasoning: the backend attaches a preceding signature to a following `functionResponse`, text, or media part, thought-text parts in user turns are a decode error, surviving user thought parts are refused with a client error, and reasoning in system instructions is refused by the encoder. Signed media parts keep both their signature (exact reasoning part) and their media content. The `reasoning_replay` cap is not claimed for pre-thinking families (Gemini 1.x, non-thinking 2.0 Flash; Anthropic Claude 2 generation and Claude 3 / 3.5, which predate extended thinking's arrival with Claude 3.7 Sonnet — on Bedrock and hosted Anthropic Messages alike, neither the cap nor any replay dialect is declared for them, so history degrades explicitly at admission and direct encoder callers fail closed at projection).

### OpenAI Responses exact posture

- **Allowlist only:** unknown fields / non-array summary|content fail closed; incomplete drafts never commit to TurnStore.
- **Presence:** `encrypted_content` and `content` distinguish absent vs null vs value; empty summary array is legal.
- **Streaming primary:** backends always stream; frontend nonstream collects the same canonical stream (no backend nonstream path).
- **Replay:** Responses backends restore exact Opaque only — no `ToParam()` / summary synthesis fallback.
- **Combinations:** Chat↔Chat, Responses↔Responses, Chat FE/Responses BE keep dialect identity. Responses FE/Chat BE bridges plaintext history (Responses/OpenResponses/Anthropic-thinking text) into the Chat `reasoning_content` field for catalog-eligible chat backends; a part carrying a signature or non-null encrypted capsule is unbridgeable even beside plaintext, and capsule-only history (encrypted-only, signature-only, redacted) is likewise unbridgeable; both use reject/`log_skip` via the per-attempt strip. A missing foreign-dialect artifact may likewise restore onto a Chat-support candidate through the per-placement plaintext bridge (pure plaintext only; capsule-bearing mismatches use reject/`log_skip`).
- **State:** process-local TurnStore; restart/rebalance loses artifacts. Unmatched catalog/rule candidates remain fully inert.

## Failure policies

| Classification / fault | Behavior |
|------------------------|----------|
| `preserved` | Leave client reasoning unchanged |
| `missing` + unique match | Restore at recorded positions (`restore` action) |
| `lossy_echo` + unique match | Replace the turn's client reasoning with the exact artifact at recorded positions on the attempt clone (`restore` action; native, or bridge-converted per candidate support). Observe records `lossy_echo` only, with no mutation |
| `conflicting` / `ambiguous` / `unmatched` | Non-mutating (`on_ambiguous` is `log_skip`) |
| Unrepresentable dialect | `reject` → `exclude_candidate` / `log_skip` → continue without restore |
| Store/state errors | `reject` → exclude candidate; `log_skip` → continue without restore |
| Observer/store append failure | Fail-open on committed output; never triggers retry after first content |

### Derivable lossy echoes (scoped exception to never-rewrite)

A turn anchored to exactly one artifact whose client reasoning is a lossy projection of that artifact upgrades to the exact artifact instead of staying `conflicting`, when every corresponding reasoning part (by ordinal among reasoning parts) carries at least one identity proof: a non-empty equal provider ID (part, item, or Responses-envelope identity, compared on the backfilled view restore inserts), or non-empty string-equal extracted plaintext (Summary, then Content, then Text; no trimming beyond that extraction). The two proofs are alternatives, not a conjunction: an equal non-empty provider ID trumps a plaintext mismatch — edited or frontend trim/glued client text still upgrades, and the client plaintext is discarded in favour of the exact artifact — while string-equal plaintext upgrades despite a differing or absent ID. Edited plaintext remains `conflicting` only when neither proof holds. Client and artifact reasoning counts must be equal and non-empty, and neither a differing signature nor differing encrypted content (where both sides carry one) is derivable. The upgrade runs only on the per-candidate clone: existing reasoning in that turn (standalone and embedded) is removed and the artifact placements are inserted at their recorded boundaries, natively or bridge-converted per candidate support, with all other turn content unchanged. Lossy-echo turns are not compression candidates, and observe mode only counts them.

Everything else about conflicting history is unchanged: differing ID with differing/absent plaintext (including edited plaintext with neither proof), extra or missing client parts, differing signatures/encrypted values where both sides carry one, and ambiguous anchors remain `conflicting`/`ambiguous` and untouched, and upgrade ineligibility by itself never excludes a candidate. Only a derivable lossy echo whose artifact the candidate cannot represent follows `on_unrepresentable` (`reject` excludes, `log_skip` continues with the client turn untouched), exactly like a missing restore.

Carrier-tightened equality and `on_unrepresentable` (intentional strict fidelity): `preserved` now also requires equal Summary/Content/EncryptedContent carriers on the backfilled view, so an echo that dropped encrypted content reclassifies from `preserved` to `lossy_echo`. If that artifact cannot be represented by the candidate (neither native dialect nor bridgeable chat plaintext), `on_unrepresentable` applies exactly as it does to a missing restore: `reject` excludes the candidate, even though the lossy client turn would have been servable untouched before the tightening, and `log_skip` serves the client turn untouched. This exclusion is the accepted strict-fidelity semantics, not an upgrade-mechanics failure.

Upgrade mechanics failures never exclude: if applying an otherwise eligible upgrade fails in the replacement surgery (for example, a recorded placement falls inside a single multi-part message item, so no item boundary matches), only that candidate's upgrade is skipped transactionally. The replacement is built on the attempt clone and committed only on success and validation; on failure the client turn stays byte-identical, the candidate is served, and the outcome remains `lossy_echo` (observed, not restored) — never a `state_error` exclusion under `on_state_error`. Other candidates in the same call still commit. A turn already carrying the candidate's resolved destination representation (including a prior bridge-converted upgrade) commits no further replacement on a repeated restore and is not recounted as restored.

## Client-sent reasoning policy (`routing.attempt_policy`)

Agent clients (Codex-style) replay the model's earlier `reasoning` items in
Responses `input`. The frontend decodes each one into a canonical
`PartReasoning`, which requires the hard `reasoning_replay` capability — and
no catalog provider profile satisfies it, so any session whose history
contains a reasoning item is rejected on every profile backend.

One route/executor-level key decides what happens when an attempt candidate
cannot replay the dialect of client-sent reasoning items:

| Value | Behavior |
|-------|----------|
| `log_skip` (default) | Strip those reasoning parts for that attempt only, leaving every other item byte-identical and order-preserved, and record one `reasoning_replay_skipped{backend}` observation plus one content-safe `reasoning_replay_skipped` decision entry per stripped attempt. Lossless candidates still receive the exact items. |
| `reject` | Refuse that candidate exactly as before (existing failover to the next candidate). Strict operators who need full fidelity set this. |

```yaml
routing:
  # Default: strip unrepresentable client-sent reasoning per attempt.
  # Set to "reject" for strict fidelity (today's behaviour).
  attempt_policy: log_skip
```

**Explicit reversal notice.** The archived
`openai-responses-reasoning-preservation` requirement line 34 states that
hard `reasoning_replay` capability semantics "shall remain non-downgradeable".
That still holds for the legacy negotiation seam — and for proxy-restored
reasoning under `on_unrepresentable: reject` — but it is **reversed for
client-sent reasoning**: under the default `log_skip`, `reasoning_replay`
downgrades per attempt through the existing `aipapi` Negotiate seam, gated on
the resolved policy and never globally. Reasoning items are hidden model
state, not transcript, so omitting one asserts nothing false; reordering
model-authored items stays forbidden and refuses instead.

**Unified rule.** Proxy-restored and client-sent reasoning follow the same
per-candidate outcome: under `log_skip` the proxy never restores into a
candidate that cannot represent the reasoning (natively, or as bridged
chat plaintext for plaintext-bearing foreign parts), and both provenances share a single
downgrade record per stripped attempt (no double strip, never a mutated shared
call — later lossless candidates still negotiate against the exact items).
Under `reject`, the restore path keeps its existing `on_unrepresentable`
behaviour.

## Bounds and privacy

- Artifacts are capped by TTL, turns/session, bytes/turn, and bytes/session.
- The process-local store is also bounded process-wide: at most 1024 sessions and 256 MiB of retained reasoning (raised to `max_session_bytes` when that is larger). An append that would exceed either bound evicts the least recently active other sessions whole (counted as `evicted`).
- Oversize reasoning is discarded (safe `oversize` outcome).
- Feature telemetry / `BuildSafeInventory` expose only fixed outcomes and aggregate counts/bytes: `observed`, `preserved`, `missing`, `restored`, `text_bridged` (restores that crossed a lossy plaintext bridge into chat), `lossy_echo`, `ambiguous`, `conflicting`, `unmatched`, `unrepresentable`, `state_error`, `evicted`, `oversize`. Applied lossy upgrades report `restored` (with the usual restored count/bytes); a merely observed lossy echo reports `lossy_echo`. CLI `aipstd inventory` shows participant posture only (not these aggregates).
- Never log reasoning text, signatures, opaque JSON, anchors, excerpts, or session partition keys.

## Optional semantic compression (follow-up, disabled by default)

Additive nested `compression` under this feature; standard injected `reasoning-output-preservation: restore` ships with `compression.enabled: false` and no compressor route. Enabling requires explicit `route` and `egress_policy_ref`; config validation rejects missing route/policy, unknown keys, non-positive bounds, unsafe maxima, and aggregate limits smaller than per-session limits.

- **Lossy and bounded, never exact.** Only canonically `openai.chat.reasoning_text.v1` plain text without signature/opaque/exact authority is eligible (`ReplaySemanticText`); OpenAI Responses exact items (`openai.responses.reasoning_item.v1`), Anthropic signed `thinking` / `redacted_thinking`, encrypted/opaque, unknown dialects, and mixed exact-bearing placements fail closed and never enter compressor input. Truncation/token dropping is not claimed as semantic equivalence; raw `max_output_bytes` is enforced before JSON decode and decoded `max_surrogate_bytes` + savings (`min_saved_bytes`, `min_savings_ratio`) are validated after decode.
- **Disabled default, no exact-compression fallback.** `compression.enabled` omitted/false produces zero compressor requests, pending state, surrogate bytes, compression telemetry, or additional billable inference — byte-equivalent to preservation without compression. `enabled: true` defaults to `mode: shadow`; no `max_surrogate_bytes` compression without explicit `mode: active`.
- **Shadow vs active.** `shadow` executes the full lane (classification → reservation → egress decision → detached no-tools auxiliary submit → non-blocking Poll adoption → raw-bound extraction → strict decode → CAS attach) but every `AttemptTransform` still replays the original reasoning; evidence is `shadow_ready` hypothetical only. `active` replays a surrogate only when the same canonical classifier still returns `ReplaySemanticText`, the stored surrogate correlates (artifact ID, original digest, `SemanticDigest`, `EgressPolicyHash`, policy revision), existing destination `ReasoningReplaySupport` can represent the original dialect, and all byte/savings bounds pass — every uncertainty falls back to original/`on_unrepresentable`.
- **Privacy / egress gate.** `SemanticText` does not imply sensitivity clearance. Before any remote compressor submission the selected `route`, purpose `reasoning_semantic_compression`, and originating trusted scope pass an allow / `redact_then_allow` / `deny` decision. `deny` or missing required policy skips compression; `redact_then_allow` sanitizes via the existing trusted `secretguard` authority locally before input-byte accounting and prompt construction. Control-plane role/visibility/lineage/principal scope stay in the auxiliary envelope/execution context for authorization/billing and never enter `Call.Messages`, compressor JSON payload, or content-bearing telemetry. Explicit `route` alone is never consent.
- **Budgeted optional state never evicts originals.** Pending/surrogate bytes are accounted separately from authoritative `ReasoningBytes` FIFO and bounded both per-session (`max_pending_per_session`, `max_surrogate_bytes_per_session`/`max_surrogate_bytes`) and feature-instance aggregate (`max_pending_total`, `max_surrogate_bytes_total`). Exhaustion rejects optional state and `Forget`s submitted jobs when safe; incurred provider work remains billable. Reservation precedes provider submission; late/stale/expiry/eviction results decrement counters exactly once via CAS.
- **Config example (shadow).** See `config/examples/reasoning-preservation-observe.yaml` (disabled block plus commented `compression: enabled: true, mode: shadow, route, timeout, max_*_bytes/tokens, min_*_bytes/ratio, max_pending_* , max_surrogate_* , egress_policy_ref`). Dogfood files remain config-validation only (local-stub backend has no reasoning stream); behavioral proofs: `reasoningpreservation.TestShadowFixture_DeterministicEvidence`, `TestCompression_*`, `internal/core/auxreq` Poll tests.

## Process-local / sticky / restart

- V1 state is process-local memory owned by one feature instance.
- Restoration requires the same process and authoritative secure-session resume.
- Sticky routing helps keep eligible backends, but does not replicate artifacts across replicas.
- Restart, rebalance, or another instance → state miss (no restore) until new observations accumulate.
- Client-supplied session hints cannot access another partition.

## Runtime invariants (operators)

- Restore runs on `CloneCall(baseline)` per candidate before final eligibility/Open.
- Capture commits only on `success_released` for the winning surfaced B-leg.
- Parallel losers, cancellation, EOF/close, and gate-replaced completions do not persist pending artifacts.
- No transparent retry/failover after first downstream content event.

## Migration / compatibility

- On the **standard** `aipstd` / `runtimebundle.BuildHost` path, omitting the feature row now receives the injected enabled `restore` defaults above (catalog-only generalized defaults, or the Codex companion defaults when eligible Codex backends are present; same injection pattern as `tool-call-repair`). Shipped `config/config.yaml` and root `config.yaml` carry an explicit tighter-bounds row instead (see Enablement).
- Explicit opt-out: add a matching features row with `enabled: false` (or omit `enabled`; plain-bool decode is false). Any matching instance id or factory kind suppresses injection.
- Custom/nonstandard composition roots that do not call `EnsureReasoningOutputPreservationInConfig` are unchanged (no injection).
- Installed/enabled still leaves unmatched models inactive for that request — no store I/O, event buffering, restore, or feature telemetry; eligibility remains catalog/rule gated.
- Go v1 state is process-local only; do not expect cross-process or cross-replica continuity.

## Verification scope

The default suite checks Chat, Responses, and Anthropic protocol adapters using
local protocol emulators, including streaming, tool turns, and restore opt-out:

```sh
go test -count=1 -run TestReasoningPreservationHTTP ./internal/stdhttp/
```

These fixtures do not certify every external provider or model version.
Preservation remains gated by the configured compatibility catalog. Test a
representative conversation against your chosen provider before deployment,
and do not log reasoning text or opaque provider payloads.
