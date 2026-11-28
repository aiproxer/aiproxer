# Research & Design Decisions

## Summary

- **Feature**: `anthropic-ordered-cache-breakpoints`
- **Discovery Scope**: Extension of the canonical Anthropic route and its existing automatic-cache admission seam
- **Key Findings**:
  - The current frontend counts block breakpoints by class and drops them; the direct backend already serializes a typed top-level directive and captures final params for renewal.
  - Ordered support is a distinct provider fact: automatic top-level mapping, including Bedrock's, does not carry block positions or TTL order.
  - Provider rules make naive forwarding unsafe: four slots, `1h` before `5m`, and final-block conflicts with automatic caching.

## Research Log

### Issue and baseline

- **Context**: Issue #2018 was deferred from the automatic-cache work and names order, TTL, slot cap, final-block interaction, and message coalescing as the hard parts.
- **Sources Consulted**: `gh issue view 2018`; base commit `fba490459`; `.kiro/specs/archive/anthropic-automatic-cache-control/`.
- **Findings**: Top-level client TTL is preserved end-to-end, while tool/system/message block breakpoints are still reported reductions. Nested tool-result content is deliberately counted in the message-content class. The automatic spec explicitly deferred ordered breakpoints and provider translation.
- **Implications**: Reuse its carrier, policy, admission, and renewal seams; do not reopen automatic-cache semantics.

### Current code path

- **Context**: Identify where a marker can be attached and still be exact after coalescing.
- **Sources Consulted**: CodeGraph exploration of `DecodeMessageRequest`, `countCacheControls`, `parseTextBlock`, `parseTools`, `paramsForCall`, `buildSystemBlocks`, `buildTools`, `mergeConsecutiveAnthropicMessages`, `prepareCacheControl`; targeted reads of `pkg/aipapi` and core admission files.
- **Findings**: Canonical `Part`/`ToolDef` have no cache field; semantic extensions already carry identity-bearing residuals. SDK text and tool params accept typed cache-control values. `mergeConsecutiveAnthropicMessages` concatenates already-built blocks, so marking at build time preserves position. `JoinInstructionText` currently coalesces multiple top-level system parts into one block. Strict cache-control context and a strict count-target gate already exist for the automatic carrier.
- **Implications**: Add a second typed semantic carrier, not public part fields; mark before merge; use a breakpoint-aware system serializer only when a carrier is present; extend the existing strict gate rather than adding a new policy context.

### Provider contract

- **Context**: Determine which client layouts must be refused rather than repaired.
- **Sources Consulted**: Anthropic prompt-caching documentation and cookbook; source-check passages for mixing TTLs and automatic-plus-explicit breakpoints.
- **Findings**: Prompt prefixes render tools, system, then messages; at most four breakpoints; a top-level automatic directive uses one slot and is compatible with explicit breakpoints; longer TTLs must precede shorter TTLs. Automatic caching places a breakpoint on the last cacheable block: same-TTL explicit marking there is effectively redundant, a different TTL conflicts, and four explicit markers leave no automatic slot.
- **Implications**: Treat `default` as `5m` for validation while keeping omission on the wire; refuse invalid client layouts locally; suppress proxy-created operator enrollment when admitted breakpoints are present.

## Architecture Pattern Evaluation

| Option | Description | Strengths | Risks / Limitations | Notes |
|---|---|---|---|---|
| Semantic extension carrier | One bounded request extension with ordered anchors and TTLs | Reuses validation, admission, projection, clone, and restoration paths | Requires anchor identity checks after hooks | Selected; matches the automatic carrier precedent |
| Add cache fields to canonical parts and tools | Carry markers with content directly | Simple local attachment | Public contract growth, provider-specific field in neutral types, every adapter must notice it | Rejected by canonical-neutrality steering |
| Opaque client body forwarding | Preserve raw block JSON through the canonical route | Exact wire bytes | Bypasses routing, hooks, admission, and native forwarding boundary | Rejected; only hybrid native remains opaque |

## Design Decisions

### Decision: Independent support fact

- **Context**: Automatic top-level support must not imply ordered block support, especially for Bedrock.
- **Alternatives Considered**: (1) Reuse `CapabilityAutomaticCacheControl`; (2) add a dedicated capability and exact extension requirement.
- **Selected Approach**: A dedicated `CapabilityOrderedCacheBreakpoints`, exact requirement, and adapter flag set only on the verified direct Anthropic origin.
- **Rationale**: Keeps candidate decisions conservative and attempt-local; an automatic-only candidate degrades explicitly rather than silently dropping order.
- **Trade-offs**: One more capability and downgrade class, with no new plane or store.
- **Follow-up**: Prove a Bedrock-like automatic-only candidate is excluded before count in strict mode.

### Decision: Refuse, do not repair

- **Context**: A naive reorder or truncation would change client cache semantics and could fabricate a valid-looking layout.
- **Alternatives Considered**: (1) Drop excess or reorder TTLs; (2) refuse invalid client layouts locally.
- **Selected Approach**: Local refusal for cap, TTL-order, final-block, and malformed marker violations; preserve valid requests exactly.
- **Rationale**: Aligns with VISION's no-fabrication line and with the existing strict policy; a provider 400 is worse than an explicit local rejection.
- **Trade-offs**: Some currently served-but-invalid bodies become local 400s; they would have failed upstream anyway.
- **Follow-up**: Keep error classes content-free and covered by mock-wire cases.

### Decision: Anchor identity over raw indices

- **Context**: Hooks can mutate canonical content after decode; a bare index could attach a marker to a different block.
- **Alternatives Considered**: (1) Trust indices; (2) bind each anchor to a short content-derived digest.
- **Selected Approach**: Index plus bounded digest and scope/type; mismatch strips only this carrier and reports an explicit degradation.
- **Rationale**: Prevents misplaced cache semantics without persisting state or logging content.
- **Trade-offs**: A legitimate hook that edits a marked block loses that marker rather than guessing a new position.
- **Follow-up**: Assert mismatch behavior in adapter tests.

## Risks & Mitigations

- Risk: System block boundaries are lost by existing text joining — mitigation: emit per-part SDK text blocks only while a carrier is present.
- Risk: Operator enrollment adds an unexpected slot or conflicting TTL — mitigation: suppress fallback when ordered breakpoints are admitted; keep existing fallback when they are stripped.
- Risk: Renewal replays a stale shape — mitigation: snapshot final SDK params, already used by the existing renewal path, and assert parity in mock-wire tests.
- Risk: Strict exclusion happens too late — mitigation: extend the existing count-target gate and leave the candidate loop's pre-output ownership intact.

## References

- Issue #2018, `aiproxer/aiproxer-enterprise`.
- Anthropic, "Prompt caching": https://platform.claude.com/docs/en/build-with-claude/prompt-caching
- Anthropic cookbook, "Prompt caching through the Claude API": https://platform.claude.com/cookbook/misc-prompt-caching
- Archived spec: `.kiro/specs/archive/anthropic-automatic-cache-control/`.
- Repository instructions: `AGENTS.md`, `VISION.md`, `.kiro/steering/`.
