# Discovery Brief: unified-canonical-request-pipeline

## Problem
AIProxer currently maintains two parallel request-handling and execution pipelines for JSON create traffic: the canonical `aipapi.Call` pipeline and the optional default-off large-payload streaming fast path (`server.large_payload_fast_path` / `internal/core/largebody`, ~20k prod LOC + ~70k test LOC, 230 `.go` files referencing `largebody`). The dual-path architecture carries severe maintenance friction (parallel executors, billing/metering/compaction/session/response twins, a 28-plane eligibility census, and three 1,200–1,800-line protocol proof compilers among the repo's highest cognitive complexity hotspots). Worse, every flagship agentic coding UX feature (`agentloopguard`, `secretguard`, `pathvirtualization`, `compactioncontinuity`, `editprecision`, `reasoningpreservation`, `toolcallrepair`, `toolnamecorrection`, `powershellheredoc`, `proxymemory`, `modelsystemprompt`, `interleavedthinking`, `downstreamcacheaffinity`, `conversationview`), cross-protocol translation, gzip, and non-streaming requests statically block the wire fast path — yielding 0% hit rate in real agentic workflows and +13% to +25% worse end-to-end latency when it does fire.

## Desired Outcome
Collapse request handling back to **one unified canonical pipeline** that delivers low memory footprint, flat live-heap scaling during streaming, and lower latency automatically across all protocols, encodings, delivery modes, and 100% of agentic coding UX features — without dual-pathing, eligibility censuses, or `if wire` control-flow forks — and cleanly retire the legacy wire fast path, its `server.large_payload_fast_path` configuration, and its `aip_large_payload_*` metrics.

## Scope & Maintainer Decisions (Confirmed)
- **Full unification (Tier 1 + Tier 2):**
  1. **Single-pipeline canonical optimizations (Tier 1):** Replace `encoding/json.Decoder` preflight with streaming `jsonshape.Scanner`; replace `diag.StableCallSum`'s `json.Marshal` with streaming SHA-256 hashing; tighten ingress body/decode buffer lifecycle; adopt immutable/copy-on-write payload fields and remove redundant defensive `CloneCall`s; release `Call` retention at pre-open (metering checkpoints) and post-commit (`retryRecvStream` facts) boundaries; stream backend JSON encoding directly to upstream HTTP request bodies.
  2. **Data-layer spill-backed `ContentBlob` (Tier 2):** Introduce an immutable, lazily spill-backed `ContentBlob` representation in `pkg/aipapi` for large content fragments (inline in RAM below threshold, spill-backed to a single request-owned `0600` temp file above threshold with precomputed length and SHA-256), with streaming scan/rewrite support in built-in agentic features (`secretguard`, `pathvirtualization`, `compactioncontinuity`, `proxymemory`) and bounded heap retention for continuation features (`agentloopguard`, `interleavedthinking`), plus boundary materialization for out-of-process gRPC connectors.
  3. **Clean retirement (Option 2A):** Remove the dual wire fast path (`ExecuteLargeBody`, `AssessLargeBody`, `openWireAttemptTx`, `OpenWire`, `CompileProof` profiles, `WireEligibilitySummary`, `plane_catalog_generated.go`, wire billing/metering/compaction/response twins), reject `server.large_payload_fast_path` in strict YAML config, and remove `aip_large_payload_*` metrics and docs.
- **Size override authorized:** Maintainer authorized a change-size override where bulk deletion of the legacy wire lane exceeds the 100-`*.go`-file PR gate, while keeping implementation cleanly staged into reviewable slices.

## Boundary Candidates
- Public canonical contract (`pkg/aipapi`): immutable `ContentBlob`, reader/length/digest accessors, validation, structural clone sharing.
- Frontend create pipeline & decoders (`internal/plugins/frontends/`): single-pass streaming `jsonshape.Scanner` preflight, direct/spilled decode, immediate raw-body release, removal of `candidate.go`/profiles/wire writers.
- Core runtime & metering (`internal/core/runtime`, `internal/core/diag`, `internal/core/metering/checkpoint`, `internal/core/spill`): streaming call hashing, single-owner request spill lifecycle, copy-on-write/conditional cloning, Call-free checkpoints, post-commit retention release, removal of wire executor/assessor/twins.
- Built-in agentic features (`internal/plugins/features/`): streaming blob scan/rewrite for `secretguard` and `pathvirtualization`, digest/length reuse in `compactiondetect`, bounded snippet reads in `proxymemory`.
- Backend adapters & connector boundary (`internal/plugins/backends/`, `pkg/aipsdk/backendplugin/`): streaming JSON request encoding for essential/compatible backends, boundary materialization for gRPC connectors, removal of `OpenWire`/`wire_proof`.
- Composition, config, metrics, codegen, and guardrails (`internal/infra/runtimebundle`, `internal/core/config`, `internal/infra/metrics`, `pkg/aipsdk/feature`, `scripts/generate-feature-planes.go`, `internal/archtest`).

## Constraints
- Product vision (`VISION.md`) overrides everything: no fabricated history, no secret/credential leakage, no hidden degradation, prompt-cache byte-stability preserved.
- No dual-pathing or `if wire` branching; optimizations live inside the single canonical path and data model.
- Existing `MaxRequestBodyBytes`, `decodeqos`, `holdalive`, B2BUA continuity, and no-retry-after-first-output invariants remain authoritative.
- Baseline revision: `origin/main` at `997358608`.
