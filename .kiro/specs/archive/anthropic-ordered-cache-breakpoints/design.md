# Design Document: Anthropic Ordered Cache Breakpoints

## Overview

Carry client-authored block breakpoints as one bounded canonical request semantic and replay them at the same provider positions. The direct Anthropic adapter is the first and only V1 destination that declares exact support: every other candidate either drops only this semantic with a content-free notice in serve mode or is excluded before upstream I/O in strict mode. Invalid client layouts are refused locally; the proxy never reorders, truncates, synthesizes, or relocates a marker to make them valid.

### Goals

- Preserve tool, top-level system text, and direct message text breakpoints with omitted, `5m`, or `1h` TTL (1.1, 1.2).
- Keep unsupported positions, incapable candidates, and invalid layouts explicit and strictly refusable (2.1, 2.2, 2.3, 2.4, 3.1, 3.2, 3.3, 3.4, 3.5).
- Leave top-level automatic caching, keep-warm activation, retry ownership, and native opaque forwarding unchanged (4.1, 4.2, 4.3, 4.4).

### Non-Goals

- Bedrock Converse, other providers, compatible-endpoint opt-ins, nested tool-result flattening, and non-text breakpoint representation.
- New persisted state, a new extension stage, public part-level cache fields, or changes to provider counting endpoints.

## Boundary Commitments

### This Spec Owns

- Canonical identity, bounded data, validation, and removal of one ordered-breakpoint request carrier.
- Dedicated capability/dialect support, attempt-local admission, baseline restoration, and bounded loss reporting.
- Direct Anthropic placement of retained markers on tool and text params before and after message coalescing.
- Ingress and pre-I/O rejection of layouts Anthropic would reject: four-slot cap, `1h`-before-`5m` order, and final-block conflicts.
- The interaction between retained markers and operator top-level enrollment; the foreground-to-renewal snapshot must reproduce what was sent.

### Out of Boundary

- Automatic top-level carrier semantics and Bedrock's automatic mapping; they are independent candidates for the new support fact.
- Ordering or rewriting client content, repairing an invalid client layout, or inventing a breakpoint from operator configuration.
- Keep-warm eligibility, credential retry triggers, post-output recovery, billing, and provider count API changes.
- Hybrid native byte forwarding and all provider SDK types outside the Anthropic backend boundary.

### Allowed Dependencies

- Existing `SemanticExtension` carrier, requirement/admission, strict-policy context fact, downgrade application, prompt-cache snapshot, and Anthropic SDK param types.
- Existing frontend policy config, reduction-warning machinery, standard-plugin mock-wire harness, and operator docs.

### Revalidation Triggers

- Changing the carrier identity/data schema or layout constants; adding ordered support to another destination; changing `JoinInstructionText`, `mergeConsecutiveAnthropicMessages`, final-param snapshots, or the strict-policy binding.

## Architecture

Seams reused: the frontend decoder and reduction warnings; canonical semantic extensions and frozen admission requirements; the two existing candidate-admission points and strict cache-control fact; the Anthropic protocol adapter's final SDK params and renewal snapshot. No new plane, hook stage, store, or provider registry is introduced.

```mermaid
flowchart LR
    Ingress[Anthropic decode] --> Carrier[Ordered breakpoint carrier]
    Carrier --> Validate[Layout validation]
    Validate --> Admit[Candidate admission]
    Support[Dedicated capability and dialect] --> Admit
    Admit -->|retained| Serialize[Direct Anthropic params]
    Admit -->|dropped| Notice[Content-free downgrade]
    Serialize --> Coalesce[Message coalescing]
    Coalesce --> Wire[Provider wire]
    Wire --> Renewal[Eligible renewal snapshot]
```

### Project Boundary Questions

- Core owns the canonical carrier, validation, and admission policy; the frontend decodes it and the Anthropic backend serializes it.
- This is a bounded Anthropic implementation behind an identity-bearing canonical carrier, not a generic canonical part field.
- Streaming and non-streaming share the same final params; no provider SDK type enters core.
- No retry or failover occurs after client-visible output; existing retry ownership stays intact.
- Secure-session, diagnostics, and startup-security posture remain unchanged; diagnostics are content-free.

## Components and Interfaces

| Component | Package | Intent | Requirements |
|---|---|---|---|
| Ordered breakpoint carrier | `pkg/aipapi/ordered_cache_breakpoints.go` | Typed identity, bounded anchors, validation, strip, requirement derivation, support check | 1.1, 1.3–1.5, 2.2, 3.1–3.5 |
| Frontend decoder | `internal/plugins/frontends/anthropic/decode.go` | Extract supported markers, classify remaining losses, refuse invalid layouts | 1.1, 1.4, 2.1, 2.5, 3.1–3.5 |
| Candidate admission | `internal/core/capabilities/admit.go` | Independent preserve/downgrade/refuse gates for automatic and ordered semantics | 2.2–2.4, 3.4, 4.4 |
| Runtime wiring | `internal/core/runtime/executor_admission.go`, `executor_open_attempt.go`, `executor_attempt_transform.go` | Restore baseline carriers, apply strips, suppress excluded count targets, report downgrades | 2.2, 2.3, 3.4, 4.4 |
| Direct Anthropic serializer | `internal/plugins/backends/protocols/anthropicmessages/ordered_cache_breakpoints.go`, `invoke.go` | Attach markers before coalescing, recheck final layout, suppress operator fallback | 1.1–1.3, 1.5, 3.1–3.5, 4.1 |
| Adapter support fact | `internal/plugins/backends/protocols/anthropicmessages/backend.go`, `internal/plugins/backends/anthropic/plugin.go` | Declare exact support only for the verified native origin | 2.2–2.4 |
| Renewal and wire proof | `internal/plugins/backends/protocols/anthropicmessages/promptcache_capture.go`, `internal/standardplugins/anthropic_ordered_cache_wire_test.go` | Preserve final foreground shapes and prove them over mock wire | 1.2, 2.4, 4.1–4.3 |

### Ordered Breakpoint Carrier

Use one request-direction `SemanticExtension` with identity `aip / ordered_cache_breakpoints / anthropic`. `Data` is a bounded versioned object with an ordered list of at most four anchors. Each anchor records scope (`tool`, `system`, or `message`), structural index, part index for text scopes, a closed TTL state (`default` meaning omitted, `5m`, `1h`), and a short content-derived digest of the target tool name or text. The digest is identity evidence only; it is never logged or sent to a provider as carrier data.

Accessors return the ordered anchors or a bounded validation error. A duplicate carrier, non-request direction, wrong presence, unknown version, malformed anchor, unsupported TTL, or digest that no longer matches the referenced canonical content is invalid. `StripOrderedCacheBreakpoints` removes only this carrier; `WithoutOrderedCacheBreakpoints` removes only its dedicated capability and exact extension obligation from a frozen requirement copy.

### Layout Rules

Provider order is tools, then top-level system blocks, then messages. A client top-level automatic directive is treated as occupying the last cacheable block for these checks. Effective TTL for validation treats `default` as `5m`; the wire keeps omission. Validation applies to the supplied carriers and the client top-level automatic directive together:

- At most four explicit slots; with a client top-level directive at most three explicit markers are allowed, as documented by Anthropic. A same-TTL overlap on the last eligible block is a no-op, not a reason to remove either client field.
- No `1h` anchor after a `5m` or `default` anchor, including the top-level directive as the last cacheable block.
- A top-level directive plus an anchor on that last cacheable block is valid only with the same effective TTL; an unmarked eligible block after the last anchor leaves no conflict.
- Unknown, duplicate, or non-ephemeral markers at supported locations are local invalid requests; `null` remains absence.

The frontend refuses invalid client layouts before routing. A digest mismatch discovered after request mutation is not a client layout error: candidate admission applies the same policy as for an incapable destination, with explicit downgrade in serve mode or candidate exclusion in strict mode. The serializer never silently strips an admitted carrier. A slot, TTL-order, or final-block violation in final params remains a local pre-I/O error, never a repair.

### Admission and Diagnostics

Extend the existing two-point admission with an independent ordered gate. If the carrier is absent or the candidate declares both `CapabilityOrderedCacheBreakpoints` and the exact extension requirement, admission proceeds unchanged. Otherwise:

- strict: reject the candidate before preflight, count, or send; ordinary failover may select a capable candidate;
- serve: evaluate admission on a scratch call with only this carrier stripped and only its exact frozen obligation waived, then mark a dedicated downgrade.

`ApplyNegotiatedDowngrades` strips this carrier for the downgraded attempt only. Diagnostics use class `ordered_cache_breakpoints_unsupported` with the same bounded phase/candidate fields as the automatic notice, plus no TTL, position, text, tool name, or credential. Baseline restoration at both admission points reasserts the client's carrier so an initial strip or hook cannot become final policy. Canonical validation, including anchor digests, rechecks the post-hook attempt before preflight and count; a mismatch is handled there rather than after count. The strict count-target gate rejects an excluded destination even when only token counting is contemplated.

### Serialization and Coalescing

`SupportsClientOrderedCacheBreakpoints` is a separate adapter fact from `SupportsClientAutomaticCacheControl`. It is set only by the verified direct Anthropic origin, advertised in static and model-resolved caps and dialect support, and required again at serialization. Automatic-only candidates, including Bedrock, never inherit it.

When the carrier is present on a capable candidate, the serializer resolves each anchor by index, scope, and digest, then attaches a typed ephemeral param with the exact TTL state to the corresponding SDK tool or text block. Top-level system text is emitted as one SDK text block per canonical instruction part while the carrier is present, so a marker stays on the client's block; without the carrier, existing text joining remains. Message blocks are marked before `mergeConsecutiveAnthropicMessages`, which concatenates content without moving a marked block. Final params are rechecked for slot cap, TTL order, and final-block conflict before any provider I/O. A mismatch escaping candidate admission is a local serialization invariant error; never silently remove the carrier or attach it to another block.

`prepareCacheControl` leaves the top-level directive absent when ordered breakpoints were admitted and the client supplied none; operator enrollment remains the fallback only when no client cache semantic was admitted. When breakpoints were stripped for an incapable candidate, prior operator behavior remains.

### Renewal

Keep-warm activation is unchanged. A block-only request does not create a renewal target. For an eligible attempt with an effective top-level directive, the existing raw-param snapshot already carries foreground block markers; tests assert byte-level parity of position and TTL without synthesizing a marker or changing the top-level directive.

## File Structure Plan

### New Files

- `pkg/aipapi/ordered_cache_breakpoints.go` — carrier, validation, support, strip, and requirement helpers.
- `internal/plugins/backends/protocols/anthropicmessages/ordered_cache_breakpoints.go` — marker placement and final-layout recheck.
- `internal/standardplugins/anthropic_ordered_cache_wire_test.go` — black-box composed mock-wire cases.

### Modified Files

- `pkg/aipapi/capabilities.go`, `requirements.go`, `call.go` — capability, downgrade strip, requirement derivation, and validation registration.
- `internal/core/capabilities/admit.go` — independent ordered admission gate.
- `internal/core/runtime/executor_admission.go`, `executor_open_attempt.go`, `executor_attempt_transform.go` — baseline restoration, notices, strips, and strict count gate.
- `internal/plugins/frontends/anthropic/decode.go`, `handler.go` — supported extraction, invalid-layout refusal, reduced-count adjustment.
- `internal/plugins/backends/protocols/anthropicmessages/backend.go`, `invoke.go`, `cache_enrollment.go` — support advertisement, placement, and operator precedence.
- `internal/plugins/backends/anthropic/plugin.go` — enable the fact only for the verified native origin.
- `docs/anthropic-frontend.md`, `docs/prompt-cache.md` — operator-visible support and precedence.

## Error Handling

Malformed or client-invalid layouts fail locally with a client-safe `invalid_request_error` that names the field class but no value. Unsupported positions in serve mode keep content and add reduction counts; strict mode refuses at decode. Incapable candidates and unresolved anchors are excluded in strict mode and explicitly downgraded in serve mode. A final-layout rule violation is a local pre-I/O error; no provider request is sent and no marker is repaired.

## Testing Strategy

- Canonical table tests: absent versus present, closed TTLs, duplicate/malformed carriers, digest mismatch, strip isolation, dedicated support evidence, and frozen-requirement waivers.
- Frontend tests: tool/system-text/message-text extraction; null and malformed markers; nested tool-result, non-text, and schema-key non-cases; strict versus serve counts; hybrid external and native paths.
- Adapter tests: exact positions and TTLs including omission; system blocks; marked blocks across consecutive-message merging; anchor mismatch; operator suppression; automatic-only candidates never claim support.
- Standard-plugin mock wire: composed handler to `httptest` provider for every preserved and degraded case above; strict fallback with zero I/O to the excluded candidate, including count; final-block same-TTL and different-TTL cases; cap and ordering refusals; renewal body parity and disabled keep-warm; native hybrid bytes unchanged. No live provider calls or local race runs.

## Open Choices

- Digest width and the exact internal Go type names are implementation details; the contract requires bounded, content-free identity evidence and exact anchor resolution.
- The final-block check is repeated at ingress and pre-I/O because hooks can change the last cacheable block; no result from the first check is treated as authority for the final wire.
