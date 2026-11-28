# Requirements Document

## Introduction

Anthropic Messages clients that set top-level `cache_control` lose that
directive on AIProxer's canonical route. The proxy can even replace a requested
one-hour retention period with the operator's five-minute enrollment. Issue
[#1956](https://github.com/aiproxer/aiproxer-enterprise/issues/1956) tracks
preserving client intent without silently losing controls that a destination or
the canonical route cannot represent.

## V1 Slice

- **Delivers:** Client-owned top-level automatic caching with omitted, five-minute, or one-hour TTL, from decode through foreground dispatch and any eligible renewal.
- **First consumer:** Canonical Anthropic Messages requests routed to the direct Anthropic Messages backend.
- **Safe degradation:** Serve with a classified, content-free notice by default; offer strict refusal before upstream I/O. Do not translate a breakpoint into an automatic directive.

## Deferred

- Ordered per-block breakpoint preservation, including slot limits, TTL ordering, and last-block conflicts — follow-up after the automatic directive ships.
- Client automatic caching on Bedrock Converse — verify exact model, endpoint, operation, and TTL support before declaring representation or adding translation.
- Client-owned Converse checkpoints, other providers' cache resources or hints, and automatic-cache support for unverified compatible endpoints — separate provider-specific slices.

## Boundary Context

- **In scope:** Canonical Messages handling, including the Claude Code hybrid external arm; candidate-specific admission and pre-output failover; direct Anthropic authenticated and no-auth serializer paths; existing eligible renewal.
- **Unchanged:** Hybrid native byte forwarding, provider/credential retry eligibility, keep-warm enablement, operator enrollment defaults, and existing non-Anthropic cache controls. The feature does not promise a cache hit, cost savings, or a new live-provider validation run.

## Requirements

### Requirement 1: Preserve client-owned automatic caching

**Objective:** As an Anthropic client, I want the configured TTL to reach a capable destination rather than be replaced by the proxy.

#### Acceptance Criteria

1. When a canonical Messages request provides a top-level ephemeral cache directive with TTL omitted, `5m`, or `1h`, the proxy shall retain the client ownership and exact TTL state, distinct from no directive.
2. If the top-level directive is malformed or specifies an unsupported type or TTL, then the proxy shall reject the request as invalid before routing.
3. When a capable destination receives a request with a client directive, the proxy shall emit exactly that top-level directive, including omission of its TTL when omitted by the client, regardless of operator enrollment.
4. When a capable destination receives a request with no client automatic directive, the proxy shall retain its existing operator enrollment behavior: no marker by default, or an automatic marker with the configured TTL.
5. When a foreground attempt is retried or fails over before output, the proxy shall resolve the original client intent independently for the resulting destination, without inheriting another candidate's downgrade or altering retry eligibility.

### Requirement 2: Make unsupported controls explicit

**Objective:** As an operator, I want sessions to continue by default without silently losing cache semantics, and to be able to refuse losses explicitly.

#### Acceptance Criteria

1. When the proxy evaluates a candidate that cannot represent the client automatic directive, the proxy shall omit it only for that candidate in default serve mode and report a bounded, content-free downgrade; in strict mode it shall exclude the candidate before upstream I/O.
2. When all candidates are excluded and none can preserve the directive in strict mode, the proxy shall return a classified refusal without contacting an excluded candidate.
3. When a canonical request declares a breakpoint on a tool, a system block, or a message content block, the proxy shall report the unsupported breakpoint in serve mode or refuse before upstream I/O in strict mode. In serve mode it shall preserve the content and shall not forward, relocate, or turn the breakpoint into an automatic marker. Independently configured operator enrollment remains a fallback, not breakpoint emulation.
4. When the Claude Code hybrid external arm receives cache controls, the proxy shall apply the canonical cache-control policy. While the hybrid native arm is forwarding opaquely, the proxy shall retain its existing byte-forwarding behavior.
5. The proxy shall report cache-control losses using bounded classes without directive values, request content, or credentials.

### Requirement 3: Keep foreground and renewal consistent

**Objective:** As an operator using keep-warm, I want renewal to use the cache policy that was actually sent, not a policy reconstructed from configuration.

#### Acceptance Criteria

1. When an eligible successful foreground attempt supplies cache evidence, the proxy shall derive its observation and renewal target lifetime from that attempt's effective directive.
2. When the proxy renews an eligible target, it shall reproduce the foreground top-level directive including omitted TTL, with no new or moved breakpoint.
3. While operator keep-warm is disabled, the proxy shall not start warm-up or renewal activity merely because a client directive was forwarded.
