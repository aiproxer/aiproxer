# Completion evidence

[PR #2252](https://github.com/aiproxer/aiproxer-enterprise/pull/2252) closed [#2045](https://github.com/aiproxer/aiproxer-enterprise/issues/2045). The reviewed PR head was `13e6c944355f5cdfb3e96ac19cc333aa928ff55b`. Its squash was `705de237b78696c649133efa904d6791e1f22b1c`. Integrated verification passed at `c0975d239af4a6ed263881df0681fe73c72f7871`, with every delivered path matching the merge.

| Requirements | Verification |
| --- | --- |
| 1 and 2.4–2.5 | Exact backing-deadline lookup, publication refusal, selected-v2 reopen, malformed or incomplete selection, and live quota controls passed. Stock construction reads one selector in a fresh process. |
| 2.1–2.3 | The stock constructor, registered preserver and scheduler preserve a pending branch and job through retained-store handoff. Stale or missing turn authority leaves the branch and event unchanged. A fresh capture can merge and forget the same job once without submitting it again. |
| 3 | The real target write stall did not block a peer commit and read. Thirty matched mutation cells at 2, 100 and 1,024 branches recorded one target encoding and one write per operation. Candidate publication and refusal shared the same process store and scheduler. |
| Runtime integration | Focused state, featurehost and runtimebundle controls, 42 named core compaction cases, the tagged owner-callback gate, and 22 spawned stock-binary smoke journeys passed. |

Private hosted Actions was unavailable. The PR records matched work evidence and the bounded 1,024-slot startup initialization. The legacy cold first-turn plan-carrier revision condition was reproduced independently and remains outside this registry change. Capacity beyond the supported branch bound and cross-stage source reuse remain deferred.
