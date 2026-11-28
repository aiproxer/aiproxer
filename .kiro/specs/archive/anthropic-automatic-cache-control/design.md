# Technical Design: Anthropic Automatic Cache Control

## Overview

Carry the client's automatic cache directive as one bounded canonical semantic. Each candidate is admitted against its own ability to represent that semantic. Only the destination serializer chooses between the admitted client directive and operator enrollment; the renewal observer consumes the serialized decision instead of repeating it.

## Boundary Commitments

- **This spec owns:** validation and classification of cache controls at canonical Anthropic ingress; one typed request semantic and its attempt-local admission; direct Anthropic Messages serialization; preservation of the effective directive on eligible renewal.
- **Out of boundary:** ordered breakpoint translation, compatible-endpoint opt-ins, Converse translation, count endpoint changes, hybrid native changes, and changes to keep-warm activation, persistence, accounting or retry eligibility.
- **Allowed dependencies:** frontend and backend depend on the canonical API; runtime uses canonical capability and exact-dialect facts; only the Anthropic adapter uses Anthropic SDK types. Reuse the current admission, degrade/report, and cache observation paths; add no extension stage, plane, or provider registry.
- **Revalidation triggers:** changes to public carrier identity or validation, frozen admission or projection rules, destination eligibility, and prompt-cache profile/renewal formation.

## Architecture

```mermaid
flowchart LR
    Ingress[Canonical Anthropic decode] --> Baseline[Original client semantic]
    Baseline --> Admission[Initial and post-hook candidate admission]
    Support[Candidate capability and exact dialect] --> Admission
    Admission -->|admitted attempt clone| Params[Anthropic SDK params]
    Config[Operator enrollment fallback] --> Params
    Params --> Foreground[Authenticated or no-auth send]
    Params -->|existing eligible observation only| Renewal[Renewal snapshot and lifetime]
```

| Component | Responsibility | Requirements |
|---|---|---|
| Canonical carrier | Typed request value, identity, validation and requirement derivation | 1 |
| Frontend handler | Decode, report unsupported breakpoint locations, and bind the trusted policy | 1, 2 |
| Candidate admission | Choose preserve, downgrade or refusal without changing the baseline | 1, 2 |
| Anthropic backend | Advertise actual support, resolve precedence, and serialize | 1, 2 |
| Cache observation and renewal | Use the same resolved shape and a derived scheduling lifetime | 3 |

### Canonical carrier

Reuse `Call.SemanticExtensions` with one request-direction identity (`aip`, `automatic_cache_control`, `anthropic`). The identity means **client-authored**, not operator enrollment. A typed TTL enum has `default` (wire omission), `5m`, and `1h` variants. Construction and typed access validate a closed, normalized value; absent means no matching extension, not a null or default-valued extension. Validate the exact identity, direction, presence, bounded payload, and uniqueness on canonical validation. No client JSON, `Call.Extensions`, or `PromptCacheKey` is used to store this value.

The known carrier derives `automatic_cache_control` capability plus its exact extension requirement, **not** `opaque_extensions`. Unlike general opaque content, it has a dedicated capability and an independently waivable obligation. This lets a destination declare this one feature without claiming general opaque support, and ensures waiving it never weakens another extension. Shape projection may carry this request-level sidecar only when its exact identity is supported by the target and the adapted call retains it. Standalone projections that cannot retain it must still refuse, as must projection of other unsupported residuals.

### Ingress and operator policy

Add `cache_control_policy: serve|reject` to the Anthropic frontend plugin config, defaulting to `serve`. Normalize and validate it during config decode. Use the same generation-bound policy for ingress breakpoints and candidate-level automatic caching. Carry only strictness in a trusted internal request context fact from the canonical handler; do not send it to the provider or make it a client-populated option. Requests without a bound policy default to serve for this semantic alone. The ordinary and hybrid external handlers use the same decoder and configured policy; native forwarding never enters this path.

- Top level: require exactly a valid ephemeral directive, with optional `ttl` of `5m` or `1h`. Reject null, malformed fields, unknown keys and ambiguous duplicate directive keys. Errors name the field but do not echo values.
- Block level: detect field presence in actual tool definitions, system blocks, message content and recognized nested tool-result content. Do not search arbitrary JSON such as tool schemas, tool arguments or document source data. Use the existing decode limits and bounded classes (`tool`, `system`, `message_content`). In serve mode report via the existing per-handler-generation reduction warning and preserve content/order; in reject mode return an invalid-request error before routing. Never promote a breakpoint to a top-level directive. If both forms appear, serve mode strips the block directive and retains the valid top-level one unchanged; strict mode refuses.

### Candidate admission

Use the existing initial and post-hook candidate admission boundaries. Evaluate both the candidate's effective dedicated capability and an exact extension identity, without accepting an opaque wildcard as evidence of implementation. When either is missing:

- **Reject:** return a classified unsatisfied cache-control capability before candidate preflight, count or send. Preserve ordinary strict failover to a capable candidate. If none can serve, the existing capability rejection path returns a client-safe error.
- **Serve:** evaluate admission on a scratch view without this exact carrier, before any ordered/legacy projection. Copy the frozen requirement slices and remove only the dedicated capability and exact identity for this waiver. Admission still checks transport, projection and every unrelated requirement. An otherwise accepted candidate returns a typed cache-control downgrade; the executor applies it only to that candidate's clone before sizing or dispatch, and reports the bounded class `automatic_cache_control_unsupported`, without TTL or request content. A failed residual admission is still a rejection.

The original request and frozen baseline never mutate. At post-hook admission use the original client value as the authority for this one semantic, so an initial strip or a hook cannot silently become final policy. Re-evaluate the post-hook candidate and apply the final decision before provider I/O. Use attempt-local bookkeeping if needed to avoid duplicate notices across the two checks. Late adaptation and final conversation-view reassertion must preserve the admitted selection, never restore a stripped marker. Existing reasoning downgrade behavior must not replace the frozen cache obligation or allow the cache waiver to weaken unrelated obligations.

### Destination support and serializer

The stock native adapter explicitly enables support for the ordinary direct Anthropic API origin. Keep custom/unverified compatible endpoints and other providers unsupported in V1; no inference from protocol name, model prefix, key presence, or operator enrollment. The claim is stable for the selected candidate and runtime generation and does not depend on mutable request content, so the initial strict check can exclude an incapable candidate before even a provider-backed count. Configure tests with an explicit protocol-adapter support declaration or an injected HTTP client targeting the native factory without live I/O. The shared Messages adapter uses the same support declaration for static/model-resolved caps, exact extension advertisement and serialization. It must not silently consume an admitted client marker when instantiated without support.

Resolve one `MessageNewParams.CacheControl` before either streaming branch:

1. Admitted client directive: use its typed TTL or omit the TTL field for provider default.
2. No client automatic directive: retain configured operator automatic enrollment and TTL when enabled.
3. Otherwise: leave `CacheControl` absent.

Delete the cache-specific `option.WithJSONSet`; other request options and credential behavior remain unchanged. Both auth branches and credential retries use the prepared params. Use the SDK's typed constructor and assert the outbound `type` and TTL presence, not just an inferred cache hit.

### Observation and renewal

Preserve existing observation/profile eligibility and operator gating, including the current auth/enrollment gates. Forwarding a client directive alone neither activates a controller nor schedules renewal. For eligible attempts, the actual resolved params are the sole source of the snapshot's top-level `cache_control` and observation/target TTL. Explicit TTLs set the lifetime directly; an omitted TTL remains omitted in the snapshot and supplies `5m` only for duration calculation. Remove operator TTL from observation state. If the params have no directive or cannot produce a valid snapshot, do not issue a target. Do not synthesize a last-system-block marker as fallback. Existing renewal-only request changes (output bound, stream flag, incompatible generation controls) may remain; they must leave the top-level directive untouched.

## File Structure Plan

| Path | Change |
|---|---|
| `pkg/aipapi/automatic_cache_control.go` | New typed carrier, identity and validation helpers |
| `pkg/aipapi/call.go`, `pkg/aipapi/capabilities.go`, `pkg/aipapi/requirements.go` | Register validation and the scoped capability/exact obligation |
| `pkg/aipapi/admission.go`, `pkg/aipapi/projection.go` | Admit the typed semantic or record its narrow waiver before projection |
| `internal/core/capabilities/cache_control_policy.go` | New internal policy context fact |
| `internal/core/capabilities/admit.go`, `internal/core/runtime/executor_admission.go` | Thread policy and apply/report admitted downgrade |
| `internal/core/runtime/executor_open_attempt.go`, `internal/core/runtime/executor_attempt_transform.go` | Apply the result at the two existing admission boundaries |
| `internal/plugins/frontends/anthropic/config.go`, `internal/plugins/frontends/anthropic/decode.go`, `internal/plugins/frontends/anthropic/handler.go` | Validate policy and directive, classify block presence and bind policy in the canonical handler |
| `internal/plugins/backends/anthropic/plugin.go` | Declare support only for the verified native API origin |
| `internal/plugins/backends/protocols/anthropicmessages/backend.go`, `internal/plugins/backends/protocols/anthropicmessages/cache_enrollment.go` | Declare capability and dialect, then prepare typed params for both branches |
| `internal/plugins/backends/protocols/anthropicmessages/cache_runtime.go`, `internal/plugins/backends/protocols/anthropicmessages/promptcache_capture.go`, `internal/plugins/backends/protocols/anthropicmessages/promptcache_controller.go` | Observe effective lifetime and capture params without re-injecting a marker |
| `internal/standardplugins/anthropic_cache_wire_test.go` and adjacent package tests | Assert the real wire and candidate decisions |
| `docs/prompt-cache.md`, `docs/anthropic-frontend.md` | Explain precedence, degradation policy, keep-warm independence and deferred Converse support |

## Testing Strategy

- **Carrier and admission:** absent versus explicit default, both explicit TTLs, malformed/ambiguous values, clone isolation, both halves of support, strict failure and serve downgrade. Preserve an unrelated frozen extension and exercise a legacy-to-ordered incapable destination. Verify that the post-hook recheck cannot silently lose or revive the directive.
- **Mock-wire matrix:** absent with disabled/automatic `5m`/automatic `1h`; default with configured `1h`; explicit `5m`; client `1h` with configured `5m` or disabled. Cover both auth branches, a same-candidate credential retry and a pre-output failover that crosses support boundaries. Check strict-refused candidates receive no I/O and successful degraded candidates report the class.
- **Block policy:** tool/system/message/nested tool-result locations; ignore same-named keys in adjacent JSON; combined top-level and block control; hybrid external obeys policy and native forwarding is unchanged.
- **Renewal:** compare actual foreground and renewed `cache_control` against a mock provider, for omitted and explicit TTL; assert `CacheTarget.TTL`/expiry independently and confirm no client-triggered renewal when keep-warm is disabled. No paid or live calls.
