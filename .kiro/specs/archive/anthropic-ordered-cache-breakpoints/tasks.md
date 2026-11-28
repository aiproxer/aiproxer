# Implementation Plan

- [x] 1. Define the canonical ordered-breakpoint contract and independent admission rule
  - Add the bounded identity-bearing carrier, closed TTL state, ordered anchors, digest identity, validation, strip, dedicated capability, exact requirement, and support helpers.
  - Derive and waive only this semantic's obligation; leave the automatic carrier and unrelated frozen requirements untouched.
  - Refuse malformed carriers and invalid slot, TTL-order, or final-block layouts locally without echoing values.
  - Observable completion: canonical tests distinguish present from absent, all closed TTL states, duplicate/malformed carriers, digest mismatch, strip isolation, and an automatic-only candidate that fails ordered support.
  - _Requirements: 1.3, 1.4, 2.2, 3.1, 3.2, 3.3, 3.4, 3.5_
  - _Boundary: public canonical contract and core capability policy_
  - _Validation: go test -count=1 ./pkg/aipapi ./internal/core/capabilities_

- [x] 2. (P) Decode supported breakpoints and classify every remaining loss
  - Extract breakpoints from tool definitions, top-level system text blocks, and direct message text blocks, including omitted TTL, without changing content or order.
  - Keep nested tool-result and non-text markers as content-free serve reductions or strict decode refusals; reject malformed supported markers and client-invalid layouts before routing.
  - Apply the same policy on the hybrid external arm and leave native hybrid bytes opaque.
  - Observable completion: frontend tests prove exact anchors and TTLs, unchanged reduction classes and counts, no schema/argument/document false positives, and no executor call on strict refusals.
  - _Requirements: 1.1, 1.4, 2.1, 2.5, 3.1, 3.2, 3.3_
  - _Boundary: Anthropic frontend plugin_
  - _Depends: 1_
  - _Validation: go test -count=1 ./internal/plugins/frontends/anthropic_

- [x] 3. (P) Serialize retained breakpoints on the direct Anthropic route
  - Add the separate adapter support fact, advertise it in static and model-resolved capability and dialect facts, and require it again at serialization.
  - Attach typed markers to tool and text params before coalescing, preserve per-part system text boundaries only when a carrier is present, and recheck the final layout before I/O.
  - Suppress operator top-level enrollment when breakpoints were admitted; keep its existing fallback when they were stripped.
  - Observable completion: adapter tests assert exact wire positions and TTLs after consecutive-message merging, fail-closed behavior on an unresolved admitted anchor, local refusal on client-invalid final layouts, and no synthesized marker or operator slot.
  - _Requirements: 1.1, 1.2, 1.3, 1.5, 2.2, 3.1, 3.2, 3.3, 3.4, 3.5, 4.1_
  - _Boundary: Anthropic backend and Messages protocol adapter_
  - _Depends: 1_
  - _Validation: go test -count=1 ./internal/plugins/backends/protocols/anthropicmessages ./internal/plugins/backends/anthropic ./internal/plugins/backends/bedrock_

- [x] 4. (P) Wire both cache semantics through candidate admission
  - Restore the baseline ordered carrier at the transform and post-hook admission points and apply only attempt-local strips after an admitted downgrade.
  - Exclude incapable candidates before preflight, count, or send in strict mode; report one bounded, content-free downgrade class in serve mode without double-reporting across points.
  - Extend the strict count-target check to the ordered carrier and leave retry, failover, and post-output ownership unchanged.
  - Observable completion: runtime tests prove baseline reassertion, explicit policy handling of anchor mismatch, capable fallback, zero I/O to an excluded count target, and diagnostics without TTL, position, text, tool name, or credential.
  - _Requirements: 2.2, 2.3, 2.4, 3.4, 4.4_
  - _Boundary: core runtime orchestration_
  - _Depends: 1_
  - _Validation: go test -count=1 ./internal/core/runtime_

- [x] 5. Prove composed wire behavior and capable fallback
  - Drive the stock frontend-to-backend route against an `httptest` provider and assert final JSON for tools, system text, message text, omitted TTL, explicit TTLs, and consecutive-message merging.
  - Cover same-TTL and conflicting final-block cases, cap and TTL-order refusals, serve degradation, strict capable fallback with zero excluded-candidate I/O including count, and native hybrid opaque forwarding.
  - Observable completion: black-box wire tests pass with no live provider calls and show no proxy-created marker or reordering.
  - _Requirements: 1.1, 1.2, 1.3, 1.5, 2.1, 2.2, 2.3, 2.4, 2.5, 3.1, 3.2, 3.3_
  - _Boundary: standard-plugin composition and mock-wire tests_
  - _Depends: 2, 3, 4_
  - _Validation: go test -count=1 ./internal/standardplugins -run Cache_

- [x] 6. Close renewal, operator docs, and merged-main acceptance
  - Assert that eligible renewal bodies reproduce foreground breakpoints and TTLs, that block-only requests do not activate keep-warm, and that top-level directive precedence is unchanged.
  - Keep the Anthropic frontend and prompt-cache operator docs aligned with shipped locations, policy behavior, final-block TTL handling, separate provider support, and deferred scope.
  - Leave this task unchecked until the change is merged and the same renewal, focused wire, docs, and Kiro checks pass on verified `origin/main`; a green branch is not merged-main proof.
  - Observable completion: renewal and disabled-keep-warm tests pass, documentation describes only shipped behavior, and repository Kiro checks are green on the merged revision.
  - _Requirements: 2.2, 4.1, 4.2, 4.3, 4.4_
  - _Boundary: backend cache runtime, mock-wire tests, operator docs, and merged-main acceptance_
  - _Depends: 3, 5_
  - _Validation: go test -count=1 ./internal/plugins/backends/protocols/anthropicmessages ./internal/standardplugins -run Cache; make docs-check; go run ./tools/kiro/kirocheck; verify the merged `origin/main` revision_
