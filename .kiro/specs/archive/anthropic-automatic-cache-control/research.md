# Research and Design Decisions

These notes record evidence and rationale for the proposed design.

## Repository baseline

Reviewed `dc664dd72b38b193518497238e54a0f6f81b82f4`. The existing
`TestAnthropicCacheEnrollmentWire` in `internal/standardplugins/anthropic_cache_wire_test.go`
is an outbound-body characterization, not proof of client directive preservation.

- `internal/plugins/frontends/anthropic/decode.go` does not read top-level
  `cache_control`. Check only actual breakpoint-bearing block positions
  (including supported nested tool-result content), not arbitrary objects in
  tool schemas, arguments, or document sources. The hybrid external arm calls
  the canonical handler; the native arm must remain opaque.
- `pkg/aipapi/semantic_extension.go` supplies a bounded identity-bearing
  carrier, and `pkg/aipapi/call_clone.go` deep-copies its data. Use a typed
  cache-specific value and exact identity; neither the OpenAI key hint nor an
  arbitrary extension map is a substitute.
- `pkg/aipapi/requirements.go` currently derives both the generic opaque
  capability and an exact requirement for semantic extensions.
  `pkg/aipapi/projection.go` also rejects nonempty semantic extensions on
  legacy/ordered shape conversion. Advertising a capability alone is not
  sufficient. The design must address ordered-only destinations and remove
  only the waiver attributable to this cache carrier from the candidate's
  frozen requirements, not rebuild the entire baseline or waive other
  opaque semantics. Check the initial admission and post-hook admission in
  `internal/core/runtime/executor_admission.go`,
  `internal/core/runtime/executor_open_attempt.go`, and
  `internal/core/runtime/executor_attempt_transform.go`.
- `internal/plugins/backends/protocols/anthropicmessages/backend.go` is
  shared by native and compatible adapters and exposes model-resolved caps
  as well as static caps. Native capability and exact-extension support
  cannot be inferred from a Messages-shaped endpoint or the absence of an API
  key. Test both auth paths with an explicitly capable mock and incompatible
  paths with real negotiation.
- Anthropic SDK v1.84.0 has typed `MessageNewParams.CacheControl`; its
  `CacheControlEphemeralParam.TTL` is omitted at its zero value. Mock wire
  capture must distinguish absent directive from an explicit marker with no
  TTL. Confirm the SDK renders `type: ephemeral` in the latter case.
- `internal/plugins/backends/protocols/anthropicmessages/cache_runtime.go`
  puts operator TTL into observation and target state, and
  `internal/plugins/backends/protocols/anthropicmessages/promptcache_capture.go`
  reconstructs the marker. The wire directive and the duration used for
  expiry are separate: provider-default is omitted on the wire and currently
  means five minutes for the lifetime. Ensure the outgoing params are the
  only source of the captured directive; a failed snapshot must not fall back
  to an invented breakpoint.

## Provider evidence

- [Claude prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)
  documents the ephemeral automatic marker, the provider-default TTL and
  explicit TTLs. Block breakpoints have placement and ordering semantics
  distinct from automatic caching.
- [AWS prompt caching](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html#prompt-caching-automatic)
  documents Converse automatic caching as
  `additionalModelRequestFields={"cache_control":{"type":"ephemeral"}}`
  on named Claude model families and warns of validation errors on unsupported
  models. This corrects the blanket destination assumption in the original
  issue. V1 does not implement this mapping or infer AWS TTL eligibility
  from that example. It is distinct from the existing operator `cachePoint`.
- Use deterministic mock providers to verify serialization, policy, retries,
  failover and renewal. No live inference, cache economics, or billing changes
  are required.

## Design Synthesis

- **Dedicated obligation rather than generic opaque support.** Retain the
  semantic extension channel, but derive an independently removable capability
  for this known identity. Keeping the shared opaque capability for the new
  carrier would make it ambiguous whether a frozen opaque obligation also came
  from another feature. A new transport channel or generic downgrade registry
  is unnecessary.
- **One policy at the request boundary.** An operator-configured frontend
  policy covers both kinds of loss. Carry its strictness internally (never in
  client JSON or provider metadata), and evaluate representability at the two
  existing candidate checks where effective destination facts are available.
- **One outbound decision.** Adopt typed Anthropic SDK params rather than SDK
  JSON patching. The foreground send and renewal capture share a resolved value;
  only the renewal schedule normalizes omitted default to a duration. If capture
  fails, omit the renewal target rather than constructing a different marker.
- **No dependency additions or migrations.** Existing semantic-extension clone,
  admission, reduction-warning and cache observation paths supply the required
  seams. Provider shape is checked offline.
