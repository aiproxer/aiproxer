# Requirements Document

## Introduction

Issue #2018 defers ordered Anthropic `cache_control` breakpoints from the top-level automatic-cache work. On base `fba490459`, the canonical Anthropic Messages route preserves a client's top-level directive but still drops breakpoints on tools, system text, and message text. This slice preserves the supported locations on a capable direct Anthropic destination, keeps every other loss explicit, and refuses client layouts the provider would reject rather than repairing them.

## V1 Slice

- **Delivers:** Client-authored, ordered breakpoints on tools, top-level system text blocks, and direct message text blocks reach the same positions with the same TTL state, including omitted TTL.
- **First consumer:** Canonical Anthropic Messages traffic routed to the verified direct Anthropic Messages backend.
- **Safe degradation:** Serve with content-free downgrade notices for unsupported positions or incapable candidates; strict policy excludes incapable candidates before upstream I/O and lets a capable fallback serve.

## Deferred

- Ordered breakpoints on other backends, including Bedrock Converse; its automatic top-level mapping is separate — follow-up: separate provider slice.
- Flattening or translating nested tool-result and other non-text breakpoints — follow-up: separate scope slice.
- Public-canonical part-level breakpoint fields, persisted anchors, cross-node continuation of anchors, and compatible-endpoint opt-ins — follow-up: separate contract slice.
- New provider count endpoints, new diagnostics surfaces, and operator configuration beyond the existing cache-control policy — follow-up: separate slice.

## Boundary Context (Optional)

- **In scope:** Canonical ingress validation, candidate admission, direct Anthropic serialization, consecutive-message coalescing, native hybrid opaque forwarding versus hybrid external canonical handling, eligible renewal snapshots, and the existing operator cache-control policy.
- **Out of scope:** Bedrock and other provider cache formats, nested/non-text breakpoint representation, changing keep-warm activation or accounting, and changing credential retry or post-output recovery policy.
- **Adjacent expectations:** The existing top-level automatic-cache carrier, strict-policy request fact, and prompt-cache renewal gate continue to own their current semantics; this slice adds an independent ordered semantic rather than reinterpreting them.
- **Boundary ownership:** Anthropic frontend for decode and loss classification; canonical contract plus core candidate admission for preservation and negotiation; Anthropic backend for provider placement; docs-only explanation of operator-visible behavior.
- **Revalidation triggers:** Changes to the carrier identity or layout rules, dedicated capability facts, system-text or message coalescing, final provider payload snapshots, or the strict-policy binding.

## Requirements

### Requirement 1: Preserve supported client breakpoints

**Objective:** As an Anthropic Messages client, I want my explicit cache breakpoints to reach the same provider positions, so that my cache prefix and TTL choice are not silently changed.

#### Acceptance Criteria

1. When a canonical Messages request declares an ephemeral breakpoint on a tool definition, a top-level system text block, or a text block directly in message content, the proxy shall retain its element, order, and exact TTL state, including omitted TTL.
2. When consecutive same-role messages are merged before dispatch, the proxy shall emit each retained text-block breakpoint on the same content block and with the same TTL after the merge.
3. When a client supplies a valid supported layout, the proxy shall preserve all other content and ordering and shall not relocate, duplicate, truncate, or invent a breakpoint.
4. If a supported-location directive is malformed, duplicated, has an unknown field, has a wrong type, or names an unsupported TTL, the proxy shall refuse the request locally before routing and shall not echo the offending value.
5. Where a top-level automatic directive and a breakpoint on the last cacheable block carry the same effective TTL, the proxy shall forward both client-authored forms unchanged.

### Requirement 2: Make unsupported positions and candidates explicit

**Objective:** As an operator, I want every lost cache semantic to be visible and strictly refusable, so that partial support never looks like full support.

#### Acceptance Criteria

1. When a breakpoint is declared on a non-text block or nested tool-result content, the proxy shall report a content-free class and count in serve mode and refuse locally in reject mode.
2. When a candidate lacks ordered-breakpoint support, the proxy shall preserve any other admitted cache semantics for that candidate and shall omit only the ordered breakpoints for that attempt.
3. When a candidate lacks ordered-breakpoint support in serve mode, the proxy shall emit one bounded, content-free downgrade record that names no TTL, position, tool name, text, or credential.
4. If reject policy is active and no capable candidate remains, the proxy shall return a classified refusal and shall contact no excluded destination, including for token counting.
5. While native hybrid forwarding is active, the proxy shall forward the original bytes unchanged; where the hybrid external arm is active, it shall apply the same canonical policy as the ordinary frontend.

### Requirement 3: Refuse layouts that would be invalid upstream

**Objective:** As an operator, I want the proxy never to create a provider-invalid cache layout, while leaving valid client layouts intact.

#### Acceptance Criteria

1. If more than four cache slots would be emitted, the proxy shall refuse locally before routing rather than drop a breakpoint.
2. If a one-hour breakpoint would appear after a five-minute or omitted-TTL breakpoint in provider order, the proxy shall refuse locally rather than reorder TTLs.
3. If a top-level automatic directive and a breakpoint on the last cacheable block carry different effective TTLs, the proxy shall refuse locally rather than move or downgrade either marker.
4. When a retained breakpoint anchor cannot be matched to the same content after request mutation, the proxy shall degrade that attempt explicitly in serve mode or exclude it in strict mode instead of attaching the marker to different content.
5. The proxy shall not synthesize a breakpoint from operator enrollment, renewal logic, or a non-breakpoint cache hint.

### Requirement 4: Keep adjacent cache paths stable

**Objective:** As an operator using retries and keep-warm, I want the existing accounting and renewal boundaries unchanged apart from the newly preserved semantics.

#### Acceptance Criteria

1. When ordered breakpoints are admitted, the proxy shall leave the top-level directive absent unless the client supplied one, regardless of operator enrollment configuration.
2. When an eligible renewal target exists, the proxy shall reproduce the foreground breakpoints and TTLs in the renewal request without adding breakpoints.
3. When keep-warm is disabled, the proxy shall not start renewal solely because block breakpoints were forwarded.
4. The proxy shall resolve the original client cache semantics independently for pre-output retries and failover, and shall not retry or fail over after client-visible output.
