# Research, Brownfield Gap Analysis, and Design Decisions

## Summary
- **Feature**: `unified-canonical-request-pipeline`
- **Baseline Revision**: `origin/main` at `997358608`
- **Discovery Scope**: Complex brownfield unification (Tier 1 single-pipeline optimizations + Tier 2 data-layer spill-backed `ContentBlob` in `pkg/aipapi` + full retirement of the legacy dual wire fast path)
- **Key Findings**:
  1. The legacy large-payload wire fast path spans **~20,125 production LOC** and **~70,445 test LOC** across **230 `.go` files** referencing `internal/core/largebody`, includes 3 of the repo's top-5 cognitive-complexity functions (`CompileProof` at 542/466/451), is default-off (`enabled: false`), and is **13–25% slower** in end-to-end latency than canonical due to multi-pass disk scanning.
  2. Under `internal/core/largebody/plane_catalog_generated.go` and `eligibility.go`, **24 of 28 typed extension planes** and **all 4 `hooks.Bus` chains** statically block wire mode when occupied. Every flagship agentic coding UX feature (`agentloopguard`, `secretguard`, `pathvirtualization`, `compactioncontinuity`, `editprecision`, `reasoningpreservation`, `toolcallrepair`, `toolnamecorrection`, `powershellheredoc`, `proxymemory`, `modelsystemprompt`, `interleavedthinking`, `downstreamcacheaffinity`, `codexclientcompat`, `prerequestpolicy`, `conversationview`), plus cross-protocol translation, gzip, and non-streaming, disables the wire path — yielding a **0% hit rate** in real agentic coding deployments.
  3. Canonical's ~15× B/op allocation factor and ~42.7 MiB live streaming heap (at 5 MiB, per archived `1.10-perf-baseline.md`) stem from six concrete, fixable defects inside the single canonical path: `encoding/json.Decoder.Token` preflight (4.2×), `diag.StableCallSum` calling `json.Marshal` (1.2×–2.4×), `reqbody.ReadAll` + decode overlap (~5×), 10–14 eager `CloneCall`s per request, post-open `Call` retention in `metering.RequestHolder` and `retryRecvStream.facts` (5 retained `Call`s across a 10–60s stream!), and full-buffer backend JSON re-serialization (1.2–2×).
  4. Enterprise has **zero production dependencies** on `largebody` (only 2 compose tests and `enterprise/inventory/affected-tests.csv`).
  5. Reusable, already-tested primitives exist in-tree: `internal/core/jsonshape/scanner.go` (differential-tested against `PreflightWithContext`), `internal/core/largebody/identity.go` (`WriteCall` streaming SHA-256), `internal/core/largebody/{spill,spool}.go` (`0600` temp file spill + logical ledger), `internal/plugins/frontends/reqbody/body.go` (`ReadAllWith` wrapping gzip + `MaxBytesReader`), and Stainless SDK `option.WithRequestBody("application/json", io.Reader)` in both `openai-go/v3` and `anthropic-sdk-go`.

---

## Brownfield Gap Analysis (`kiro-validate-gap`)

### 1. Current State Investigation

#### Domain Assets & Hotspots
- **Frontend create pipeline (`internal/plugins/frontends/frontendpipe/`)**:
  - `pipe.go` (730 lines): shared `ServeHTTP` handling outer HTTP checks, `reqbody.ReadAll`, `jsonguard.PreflightWithContext`, `decodeqos.TryAdmit`, `Spec.Decode`, `diag.StableCallID`, `Executor.Execute` (with `holdalive.Wait`), and response encoders.
  - `candidate.go` (835 lines), `profile.go`, `proofmechanics.go`, `response_context.go`: 5 pre-capture gates, spill capture, same-permit `CompileProof` + `AssessLargeBody`, one-way commit to `ExecuteLargeBody`, and wire response bridging.
  - Per-frontend wire profiles: `openairesponses/profile.go` (1,390 lines, CC 451), `openailegacy/profile.go` (1,212 lines, CC 466), `openresponses/profile.go` (1,784 lines, CC 542).
- **Canonical contract (`pkg/aipapi/`)**:
  - `call.go`, `parts.go`, `items.go`, `call_clone.go`: `Part.Text`, `ContentPart.Text`, `ToolResultItem.Output` are exported Go `string`s; `Part.Content`, `ToolDef.Parameters`, `ReasoningPart` slices, `Extensions` are `json.RawMessage`/`[]byte` deep-copied by `CloneCall` (81 non-test call sites).
- **Core orchestration & wire twins (`internal/core/runtime/`, `internal/core/largebody/`, `internal/core/metering/checkpoint/`)**:
  - `executor.go` (225 lines), `executor_prepare_request.go`, `executor_prepare_secure.go` (906 lines), `executor_open_attempt.go` (1,956 lines): canonical path performing 10–14 `CloneCall`s per turn and pinning `baseline`, `ingressCall`, `conversationFilteredBaseline` in `recvTurnFacts` plus `FrontendIngress.Call` and `BackendIngress[bleg].Call` in `metering.RequestHolder` for the full stream duration. `terminalFacts()` clones those 3 `Call`s again at stream close (`terminal_evidence.go:81,104,105`). `tool_name_correction.go:158` reads `facts.ingressCall` solely to check whether a tool name appeared in ingress history.
  - `executor_execute_large_body.go` (1,830 lines) + `wire_route_model.go` + `executor_session_classification_wire.go` + wire twins in `billing_admission.go`, `metering_checkpoint.go`, `executor_compaction.go`, `terminal_evidence.go`, `attempt_open_failure.go`: parallel wire execution lane.
  - `internal/core/largebody/` (26 prod files, 10,192 LOC; 51 test files, 22,776 LOC): DTOs, spill/spool, identity hashing, eligibility/disposition compiler, authority/route/override/backend gates, splice reader, stamp validation, generated `plane_catalog_generated.go`.
- **Diagnostics & JSON validation**:
  - `internal/core/diag/stable.go:82`: `StableCallSum` executes `json.Marshal(cp)` over the entire `aipapi.Call` on every request lacking `call.ID` (and again in `StableUnix` when no wall clock is configured).
  - `internal/core/jsonshape/preflight.go` uses `encoding/json.Decoder.Token()` (~4.2× B/op), while `internal/core/jsonshape/scanner.go` in the same package already implements streaming validation with differential parity tests (`differential_test.go`).
- **Built-in agentic coding features (`internal/plugins/features/`, `internal/infra/compactiondetect/`)**:
  - `secretguard/logical_fragments.go`: already abstracts content fields into `LogicalFragment` with `replace`/`replaceText` closures and `betterLeaksLogicalFragmentSource`.
  - `pathvirtualization/rewrite/rewrite.go`: already routes through `callWalker` with explicit setter closures per field.
  - `compactiondetect/heuristic.go` + `internal/compactionfacts/`: computes per-item SHA-256 and character-length token estimates; already has streaming fact builder (`builder.go`).
  - `proxymemory`, `editprecision`, `reasoningpreservation`, `toolcallrepair`, `toolnamecorrection`, `powershellheredoc`, `modelsystemprompt`, `downstreamcacheaffinity`, `codexclientcompat`, `prerequestpolicy`, `agentloopguard`, `interleavedthinking`, `sessionclassification`.
- **Backends & connectors**:
  - Essential HTTP JSON backends: `openairesponses`, `openailegacy`, `openaicompat` (`openai-go/v3`, supports `option.WithRequestBody`), `openresponsescompat`, `protocols/anthropicmessages` (`anthropic-sdk-go`, supports `option.WithRequestBody`), `protocols/geminigenerate` (`google.golang.org/genai`).
  - `openaicompat/{wire_open,wire_proof,wire_replay}.go` (1,513 prod LOC) + `execbackend/wire.go` + `modelregistry/admission.go` (`OpenWire` wrapper).
  - `bedrock` (`aws-sdk-go-v2` `ConverseStream`) and executable gRPC connectors (`pkg/aipsdk/backendplugin/call_bridge*.go`, `items_wire.go`, `invocation_meta.go`).
- **Composition, config, metrics, codegen, archtests**:
  - `internal/core/config/{large_payload_fast_path.go,model.go,validate.go}`, `internal/core/configreload/policy.go`.
  - `internal/infra/metrics/{large_payload_prom.go,bundle.go}`, `internal/infra/runtimebundle/{build_large_body_assessor.go,build_executor.go,compile_generation.go,host_queries.go}`.
  - `pkg/aipsdk/feature/{plane.go,plane_manifest.go}` (`RequestBodyAccess`), `internal/featureplanegen/plane_eligibility_generator.go`, `scripts/{generate-feature-planes.go,quality-checks.sh,test-generate-feature-planes.sh,test-quality-checks.sh}`.
  - `internal/archtest/{core_ownership.go,plane_report.go,plane_generator.go,largebody_boundaries_test.go,largebody_static_disposition_3_7_ratchet_test.go,wire_post_commit_boundary_test.go,overlay_measure.go}`.
  - `internal/core/tokenaccounting/preflight/preflight.go` (`EvaluateWireTokenCounting` hook).

### 2. Requirement-to-Asset Map

| Req | Technical Need | Existing Asset | Gap Tag | Notes |
|---|---|---|---|---|
| 1.1–1.2 | Single canonical pipeline preserving all outer HTTP/QoS/B2BUA invariants | `frontendpipe/pipe.go`, `runtime/executor.go` | **Extend / Delete** | Remove `candidate.go`/wire forks; unify on `ServeHTTP` → `Execute`. |
| 1.3–1.4 | Reject `server.large_payload_fast_path` on startup & reload (preserve last-good) | `config/{model,validate,large_payload_fast_path}.go`, `configreload/policy.go` | **Modify / Delete** | Delete field & validator; strict YAML decoder (`KnownFields`) rejects it automatically. |
| 1.5 | Remove `aip_large_payload_*` metrics & wire capability/eligibility surfaces | `infra/metrics/large_payload_prom.go`, `largebody/eligibility.go`, `featureplanegen`, `scripts/generate-feature-planes.go` | **Delete / Clean** | Remove prom collectors, `plane_catalog_generated.go`, `RequestBodyAccess` wire metadata, wire archtests. |
| 2.1–2.5 | Immutable `ContentBlob` (inline <64 KiB, spill >=64 KiB, `0600`, random name, budget fallback, lexical cleanup, path-free error log) | `pkg/aipapi/{parts,items,call}.go`, `largebody/{spill,spool}.go` | **Missing / Relocate** | Relocate minimal spill/spool engine into `internal/core/spill` (or `pkg/aipapi` interface + core impl); add `ContentBlob` to `pkg/aipapi`; single lexical request owner. |
| 3.1–3.2 | Streaming scan/rewrite for `secretguard` and `pathvirtualization` over spilled blobs | `secretguard/logical_fragments.go`, `pathvirtualization/rewrite/rewrite.go` | **Extend** | Add chunked/windowed reader scanning (preserving cross-chunk regex/path overlap) and spill-slice rewrite without full heap materialization. |
| 3.3 | Bit-for-bit identical compaction fingerprints & canonical IDs on spilled blobs | `compactionfacts`, `compactiondetect/heuristic.go`, `largebody/identity.go` | **Extend / Migrate** | Use `ContentBlob.SHA256()` + `Len()` in `compactionfacts`; migrate `WriteCall` to `internal/core/diag` with blob streaming. |
| 3.4 | Cross-protocol fidelity & prompt-cache byte stability with spilled blobs | Frontend decoders + in-process backend encoders | **Extend** | Streaming JSON decode into `ContentBlob` + streaming JSON string escaping in backends; identical byte output to inline strings. |
| 3.5 | Seamless out-of-process gRPC connector support | `pkg/aipsdk/backendplugin/{items_wire,invocation_meta,call_bridge}.go` | **Extend** | Materialize spilled blobs at connector host boundary before gRPC marshal; zero ABI break in V1. |
| 4.1 | Streaming JSON preflight in bounded memory | `internal/core/jsonshape/scanner.go`, `jsonguard/guard.go`, `reqbody/body.go` | **Extend** | Route `jsonguard.Preflight` / ingress reading through `jsonshape.Scanner` directly (replacing `encoding/json.Decoder.Token`). |
| 4.2 | Zero-marshal streaming `StableCallSum` | `internal/core/diag/stable.go`, `largebody/identity.go` | **Extend / Migrate** | Replace `json.Marshal(cp)` with streaming canonical writer directly into `sha256.New()`; cache once on `call.ID`. |
| 4.3 | Zero-byte-copy sharing of unchanged fragments & eliminating empty-stage clones | `pkg/aipapi/call_clone.go`, `runtime/executor_prepare_*.go`, `executor_open_attempt.go` | **Extend** | `ContentBlob` pointer sharing; immutable-by-contract `RawMessage`/slices; skip clones when stages unoccupied (`RouteHint`, `conversationSnapshot`, `CompactionBeforeRequest`, `terminalFacts`). |
| 4.4 | Call-free metering checkpoints after pre-open accounting/widening | `internal/core/metering/checkpoint/{capture,widening}.go`, `runtime/metering_checkpoint.go` | **Extend** | Compute `Quantities` + 32-byte `BillableFingerprint` pre-open and clear `Snapshot.Call` (drop wire checkpoint twins). |
| 4.5 | Post-commit release of `recvTurnFacts` baselines; spill-backed continuation retention | `runtime/{recv_turn_facts,executor_recv_loop,terminal_evidence,tool_name_correction}.go` | **Extend** | Extract `ingressToolNames` set up front; clear `baseline`/`ingressCall`/`conversationFilteredBaseline` on first-visible-event commit unless `terminalDecisionEnabled` or `interleavedEnabled`; share 1 immutable baseline when continuation armed. |
| 5.1 | Streaming upstream JSON request bodies on essential/compatible HTTP backends | `openaicompat`, `openairesponses`, `openailegacy`, `openresponsescompat`, `anthropicmessages`, `geminigenerate` | **Missing / Extend** | Shared streaming JSON body writer (`WriteJSONStringFromReader`) passed via `option.WithRequestBody` (OpenAI/Anthropic) or streaming HTTP POST; Bedrock/Gemini-SDK edge fallback documented. |
| 5.2 | Independent offset-zero failover/parallel race replay of spilled blobs | `runtime/{executor_open_attempt,parallel_race}.go`, `pkg/aipapi` `ContentBlob.Open()` | **Extend** | Each `Open()` returns an independent `io.SectionReader` over the immutable spill file; no client re-read, race-safe by immutability. |
| 5.3–5.4 | Flat live streaming heap (1–20 MiB), <= wire latency, zero spill I/O below threshold | `frontendpipe/*_bench_test.go` | **Verify** | Retarget benchmark suite to unified canonical pipeline; prove flat live heap, <= wire latency, and 0 spill allocs below 64 KiB. |

### 3. Implementation Approach Options

| Option | Description | Strengths | Risks / Limitations |
|---|---|---|---|
| **Option A: Keep dual path, try to unblock agentic features in wire mode** | Build wire-native twins for all 15+ agentic features and cross-protocol codecs. | Preserves existing `largebody` code. | Exponential complexity (2× every future feature); impossible for cross-protocol translation or content-mutating features without reinventing `aipapi.Call`. **Rejected.** |
| **Option B: Tier 1 only (delete wire lane + fix canonical allocations, keep all parts in RAM)** | Remove `largebody`; apply streaming preflight, streaming hash, CoW, post-open/post-commit release, streaming encode. | No `pkg/aipapi` changes; lowest diff; faster latency; ~85% B/op reduction; flat streaming heap without continuation. | Peak transient heap stays ~1–2× payload (20–40 MiB @ 20 MiB); 100 concurrent 10 MiB `AgentLoopGuard` sessions pin ~1 GiB RAM. Does not satisfy maintainer 1C choice. |
| **Option C (Selected): Unified Single Pipeline + Data-Layer `ContentBlob` (Tier 1 + Tier 2 + Full Wire-Lane Retirement)** | One canonical pipeline with Tier 1 fixes **plus** immutable spill-backed `ContentBlob` for fragments >= 64 KiB, streaming scan/rewrite in content features, streaming upstream JSON encoding, and clean removal of the entire dual wire lane. | **1 pipeline**; deletes ~85k+ dual-path LOC; works with **100% of agentic features, all protocols, gzip, non-stream**; O(1) live heap even under `AgentLoopGuard` continuation; faster latency than retired wire lane (0 disk I/O below 64 KiB, 1 spill write + 1 streaming read above). | Touches `pkg/aipapi` (`ContentBlob` additive field/accessors) and ~230 files for bulk wire-lane deletion (mitigated via staged slices + authorized size override). |

### 4. Effort and Risk Assessment
- **Effort**: **XL** (multi-slice program: ~20k prod / ~70k test LOC deleted across 230 `.go` files, plus `pkg/aipapi.ContentBlob`, streaming frontend decode/preflight, runtime lifecycle cleanup, feature streaming scanners, and streaming backend encoders).
- **Risk**: **Medium** — all core mechanics (`jsonshape.Scanner`, `WriteCall` digest, `0600` `SpillBuffer`/`SpoolLedger`, `option.WithRequestBody`, `LogicalFragment`, `callWalker`) are proven in this codebase; primary risks are (a) subtle semantic drift if a legacy caller reads `Part.Text` directly on a spilled blob, (b) cross-chunk boundary misses in `secretguard`/`pathvirtualization` streaming scans, and (c) accidental spill-file leaks across cancellation/panic/failover paths. Each has a concrete structural mitigation below.

---

## Design Decisions & Trade-Offs

### Decision 1: Field-Specific `ContentBlob` Handles on `pkg/aipapi`
- **Context**: `pkg/aipapi.Part.Text`, `ContentPart.Text`, `ToolResultItem.Output`, and `ContentPart.FileData` are exported `string` fields used across the repo and external connectors. Replacing them wholesale breaks every test and connector immediately; leaving them inline-only prevents O(1) heap for multi-MiB blobs and `AgentLoopGuard` continuation.
- **Alternatives Considered**:
  1. Replace `Text string` with an opaque type everywhere (massive mechanical churn across every test and connector).
  2. Store spill-backed payloads in a side-table on `context.Context` keyed by part index (fragile under item insertion/reordering/filtering by `conversationprojection` or transforms — violates immutability!).
  3. **Additive immutable `*ContentBlob` field + uniform accessor methods** (`OpenText()`, `TextLen()`, `TextSHA256()`, `ReadText()`) with strict mutual exclusion enforced by `Call.Validate()` (for a fragment, either inline `Text != ""` with `Blob == nil`, or spilled `Blob != nil` with `Text == ""`).
- **Selected Approach**: Use field-specific variants of option 3, as mapped in `design.md`, so attachment bytes remain `file_data` and an independent `file_ref` is neither displaced nor reinterpreted. `pkg/aipapi/limits.go` and `pkg/aipapi/items.go` bound reference strings below the spill threshold and bound `FileData` separately. Actual OpenAI, Anthropic, and Gemini decoder paths may build data URLs in reference fields; storage must not exempt those references from their existing limits. Spilling uses the original canonical field bytes, not a new binary or JSON representation.
- **Trade-offs**: Built-in features and adapters must use `Part.OpenText()`/`TextLen()`/`TextSHA256()` (and `Call.Validate()` + `Call.MaterializeBlobs()` guard unmigrated external/connector edges). In exchange, `CloneCall` copies an 8-byte pointer, item reordering/filtering in `conversationprojection`/`compactioncontinuity` stays trivially sound, and zero `context.Context` side-tables exist.

### Decision 2: Single Lexical Spill Owner Per Request (`aip-cordis-v4` Ownership Discipline)
- **Context**: The retired wire path suffered recurring premature-close and panic-leak bugs (`large-payload-lifecycle-correctness`) because ownership transferred across two separate executors (`frontendpipe` → `ExecuteLargeBody` → `wireLifecycleEventStream`).
- **Selected Approach**: Exactly **one** `spill.Session` is created per request in `frontendpipe.ServeHTTP` (bound to the process-owned `spill.Ledger`, reusing the proven `0600` + random filename + Windows pending-delete + sanitized `OnRemovalFailure` mechanics). It is attached to the request's `Call` lifecycle (or passed via one explicit `closers` handoff to `retryRecvStream`). On any error, rejection, panic, or cancellation before stream publication, `ServeHTTP`'s lexical `defer` closes the session. On successful stream return from `Executor.Execute`, ownership transfers atomically once to `retryRecvStream.Close()` (matching `holdalive.Wait` abandonment disposal). Zero dual executors; zero double-close.

### Decision 3: Single-Pass Streaming JSON Preflight + Streaming Spill Decode
- **Context**: Canonical currently runs `reqbody.ReadAll` (1–2×) → `jsonguard.PreflightWithContext` (`encoding/json.Decoder.Token`, 4.2×) → `Spec.Decode` (3–4×).
- **Selected Approach**:
  - Replace `jsonguard.PreflightWithContext` internals with `jsonshape.Scanner` (already differential-tested in `internal/core/jsonshape/differential_test.go`), dropping preflight allocations from 4.2× to O(1).
  - For HTTP create ingress in `frontendpipe.ServeHTTP`, wrap `reqbody.WithReader` (which handles both gzip decompression and `http.MaxBytesReader`) with a single streaming pass feeding `jsonshape.Scanner`: small bodies (<64 KiB, or when raw-traffic capture / legacy `ResolveBodyRoute` is active) buffer inline; large bodies stream string values ≥64 KiB directly into `spill.Session` while accumulating bounded envelope JSON (with `ContentBlob` placeholder references) under `decodeqos` admission.
  - Because `decodeqos` must still bound concurrent decode memory without holding permits during slow client uploads: pre-validate + capture/spill chunks first (bounded to 64 KiB RAM per request + process `spill.Ledger`), then acquire ONE `decodeqos` permit weighted by admitted in-memory footprint (or decoded size) for envelope decode. When `spill.Ledger` is exhausted, gracefully degrade to in-memory `reqbody.ReadAll` under existing `MaxRequestBodyBytes` + `decodeqos`.

### Decision 4: Streaming Backend JSON Encoding via `option.WithRequestBody` (Essential HTTP Backends) vs. Boundary Materialization (Bedrock / gRPC Connectors)
- **Context**: `openai-go/v3` and `anthropic-sdk-go` both support `option.WithRequestBody("application/json", io.Reader)` while preserving SDK auth, headers, retries/error parsing, and SSE response streaming. `openailegacy/financial_prepared_send.go` also hashes canonical request params.
- **Selected Approach**:
  - Build one small shared streaming JSON emitter helper (`internal/plugins/backends/protocols/streamjson`) that writes canonical JSON objects/arrays and streams `ContentBlob.Open()` through a JSON string escaper straight into an `io.Pipe` (with bounded 32 KiB buffer and explicit goroutine cancellation on `ctx.Done()` / reader close — Cordis v4 goroutine ownership!).
  - Use it in `openairesponses`, `openailegacy`, `openaicompat`, `openresponsescompat`, and `anthropicmessages` (via `option.WithRequestBody("application/json", pr)` when any blob is spilled or body size warrants streaming, or uniformly for all create calls so there is zero branching!). Note: `financial_prepared_send.go` hashes incrementally via a `sha256` `io.MultiWriter` during encoding (or pre-send streaming hash) so FS1 prepared-send accounting stays exact without buffering the full payload.
  - For `geminigenerate` (REST `streamGenerateContent` or SDK) and `bedrock` (`ConverseStream` SigV4 structs) and out-of-process gRPC connectors (`pkg/aipsdk/backendplugin`): materialize spilled blobs strictly at the adapter/connector boundary (`Call.MaterializeBlobs`) if direct streaming is unsupported by the vendor SDK, releasing the transient string immediately once the upstream request opens (so post-open streaming heap stays flat!).

### Decision 5: Streaming Scan/Rewrite in `secretguard` and `pathvirtualization`, Digest Reuse in `compactioncontinuity`
- **Context**: Content-scanning agentic features must work on 20 MiB spilled blobs without pulling 20 MiB strings into Go heap.
- **Selected Approach**:
  - **`secretguard`**: Extend `LogicalFragment` with `Blob *aipapi.ContentBlob` + `replaceBlob func(*aipapi.ContentBlob)`. Scan spilled blobs in 32 KiB overlapping windows (overlap ≥ max detector match window, e.g. 4 KiB) feeding `betterleaks`. If 0 findings (common case), **0 bytes materialized**. If findings occur: quarantine/deny immediately, or stream-redact into a new slice on the request's `spill.Session` and swap `Blob`!
  - **`pathvirtualization`**: Extend `callWalker` to stream-scan spilled blobs in overlapping chunks (overlap ≥ max workspace path length). If no configured path prefix occurs, leave `Blob` untouched (**0 bytes materialized**). If a match occurs, stream-rewrite into a new spill slice and swap `Blob`.
  - **`compactioncontinuity` (`internal/compactionfacts`)**: Read `ContentBlob.SHA256()` (or stream `Open()` when case-folded start-marker inspection is needed on only the first/bounded bytes!) and `ContentBlob.Len()` for `EstimateTokens` — bit-for-bit parity with inline strings without full materialization.
  - **`proxymemory`**: Use `io.LimitReader(blob.Open(), maxExtractBytes)` so memory extraction reads only bounded snippets.

### Decision 6: Call-Free Checkpoints & Post-Commit Baseline Release
- **Context**: `metering.RequestHolder` retains `FrontendIngress.Call` and `BackendIngress[bleg].Call`, and `retryRecvStream.facts` retains 3 cloned `Call`s (`baseline`, `ingressCall`, `conversationFilteredBaseline`) for the entire 10–60s stream.
- **Selected Approach**:
  - **`metering/checkpoint`**: Compute `QuantitiesFromCall` and 32-byte `BillableFingerprint` (streaming over `ContentBlob.SHA256()` / `Open()`) at capture time; clear `Snapshot.Call` immediately after `enrichFrontendIngressQuantities` / `AssertNotWidened` completes (pre-open). Delete `CaptureWireFrontendIngress`, `CaptureWireBackendIngress`, and `WireAttemptEvidence` twins — ONE checkpoint model!
  - **`runtime/recv_turn_facts.go` & `executor_recv_loop.go`**: Extract scalar fields (`sessionID`, `correlationID`, `ingressToolNames map[string]struct{}`) once at assembly. On **first visible event commit**, call `s.facts.releasePostCommit()` to zero `baseline`, `ingressCall`, and `conversationFilteredBaseline` unless `terminalDecisionEnabled || interleavedEnabled` (and when continuation IS armed, retain ONE shared immutable `Call` whose large parts are spill-backed in `spill.Session`, costing ~few KiB of heap!). Remove the 3× `CloneCall` in `terminalFacts()`.

### Decision 7: Cordis v4 Ownership & Effect Map
| Resource / Effect | Owner | Acquisition Seam | Cleanup / Withdrawal | Irreversible Boundary |
|---|---|---|---|---|
| Request `spill.Session` (temp file + ledger reservation) | `frontendpipe.ServeHTTP` → transferred once to `retryRecvStream` | `frontendpipe.ServeHTTP` before decode | Lexical `defer` on pre-stream failure/cancel/panic; `retryRecvStream.Close()` after handoff; `holdalive.Wait` discard callback on abandoned stream | Temp file unlink failure emits sanitized notice (`reason=spill_remove_failed`), never revises stream verdict |
| Process `spill.Ledger` (in-flight byte cap) | `runtimebundle.ProcessServices` | Process bootstrap | Reclaimed as each `spill.Session` closes; no background worker | Budget exhaustion degrades inline (never errors request) |
| Streaming backend encoder goroutine (`io.Pipe`) | `streamjson.PipeBody` inside `Backend.Open` | Per-attempt `Backend.Open` | Closed/joined on `pw.Close()`, `pr.Close()`, or `ctx.Done()`; bounded exit before `Open` returns error or stream closes | Provider HTTP send once bytes leave socket |
| `metering.RequestHolder` checkpoints | `Executor` per-request | Pre-open ingress capture | `Snapshot.Call` cleared before `Open`; bounded `Public` + digest live until terminalization | Persisted journal fact (idempotent by `factID`) |
| `retryRecvStream.facts` baselines | `retryRecvStream` | `streamAssembler.assemble` | Released on first-visible-event commit (unless continuation armed), or on `Close()` | First client-visible event (no failover past commit) |

### Decision 8: Clean Retirement & Staged Change-Size Plan (Authorized Override)
- Because `largebody` spans **230 `.go` files**, bulk deletion exceeds the default 100-`*.go`-file PR gate (maintainer explicitly authorized change-size override in 1C, and `delivery.md` prefers clean reviewable slices).
- Recommended implementation delivery sequence (all captured within ≤12 leaf tasks in `tasks.md`):
  1. **Foundation & Tier 2 Data Layer** (`pkg/aipapi.ContentBlob`, `internal/core/spill`, `diag.StableCallSum` streaming hash, `jsonshape.Scanner` preflight).
  2. **Unified Canonical Optimizations** (frontend streaming ingress/decode prepared for spilling (injected in tests only), CoW/conditional `CloneCall` cleanup, Call-free metering checkpoints, post-commit `recvTurnFacts` release, feature streaming scanners for `secretguard`/`pathvirtualization`/`compactioncontinuity`/`proxymemory`, streaming upstream JSON encoders + connector edge materialization).
  3. **Clean Dual-Path Retirement and Spill Cutover** (activate only after consumer parity is proven; remove `candidate.go`/profiles/wire writers, `ExecuteLargeBody`/`AssessLargeBody`/wire twins, `openaicompat` wire files, `internal/core/largebody`, `server.large_payload_fast_path` config/reload, `aip_large_payload_*` metrics, `plane_catalog_generated.go`/codegen/archtests, Enterprise wire-only test cleanup, `docs/large-payload-fast-path.md`).
  - Note on `internal/qa/testdata/cognitive-complexity-baseline.json` and `growth-ratchet-baseline.json`: deleting `CompileProof` (542/466/451) and wire tests strictly *decreases* recorded entries, which `kirocheck`/ratchets allow automatically without growing baselines.

---

## Risks & Mitigations
1. **Unmigrated consumer reads `Part.Text` directly on a spilled blob** → Mutual exclusion in `Call.Validate()` alone cannot catch an inline-only consumer. Keep live canonical ingress inline through slices 1–3. Gate slice 4 on the full consumer audit, explicit compatibility materialization, and real-spill host parity with secret guarding and backend delivery active, as specified in `design.md`.
2. **Cross-chunk boundary split in `secretguard` or `pathvirtualization`** → Use overlapping sliding windows (overlap ≥ max pattern/path length) plus deterministic chunk-boundary differential tests comparing 1-byte/random-chunk spilled scans against inline string scans.
3. **Goroutine leak from `io.Pipe` streaming backend encoder on canceled/errored `Open`** → `streamjson.PipeBody` closes the pipe reader on error/cancel and waits on a done channel with `ctx.Done()` guard so zero goroutines survive `Backend.Open` return or stream close.
4. **Spool exhaustion or disk failure breaking requests** → Treat spill as a pure memory optimization: any `spill.Ledger` exhaustion or temp-file creation error degrades transparently to inline `Text` string within existing `MaxRequestBodyBytes` + `decodeqos`.
5. **Dual-path removal leaving dangling codegen/CI script hooks** → Explicitly update `scripts/generate-feature-planes.go`, `scripts/quality-checks.sh`, `scripts/test-generate-feature-planes.sh`, `scripts/test-quality-checks.sh`, `internal/featureplanegen`, `pkg/aipsdk/feature`, `internal/archtest`, and `enterprise/internal/compose/financial_*_test.go`.

## References
- Product vision: `VISION.md`
- Steering: `.kiro/steering/{product,delivery,structure,api-standards,routing-and-orchestration,tech,testing}.md`
- Superseded baseline & benchmarks: `.kiro/specs/archive/large-payload-streaming-fast-path/evidence/{1.10-perf-baseline,19.2-19.5-benchmarks,19.6-19.7-eligibility-roi}.md`
- Superseded corrective specs: `.kiro/specs/archive/{large-payload-lifecycle-correctness,large-payload-proof-and-parity,large-payload-eligibility-consolidation,large-payload-assessment-simplification}/`
- Existing reusable primitives: `internal/core/jsonshape/scanner.go`, `internal/core/largebody/{identity,spill,spool}.go`, `internal/plugins/frontends/reqbody/body.go`, `internal/plugins/features/secretguard/logical_fragments.go`, `internal/plugins/features/pathvirtualization/rewrite/rewrite.go`, `internal/compactionfacts/builder.go`
