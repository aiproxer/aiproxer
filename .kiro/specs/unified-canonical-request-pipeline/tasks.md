# Implementation Plan

> **Delivery Slicing Note**: Because retiring the legacy wire fast path removes ~20k production and ~70k test lines across ~230 Go files, execute implementation in staged PR slices matching Major Tasks 1 through 4 (each PR targeting `origin/main` or stacked cleanly). Maintainer explicitly authorized a change-size override where bulk wire-lane deletion in Major Task 4 exceeds the 100-Go-file PR gate; keep Tasks 1–3 within standard per-PR budgets.

Slices 1–3 leave production ingress inline and preserve existing wire-lane behavior. Use injected spill storage and synthetic spilled calls to exercise new code before cutover. Deliver wire retirement and production spill activation together in slice 4; do not merge or publish an intermediate activation or add an operator flag.

- [x] 1. Foundation: canonical content blobs, request spill storage, and streaming validation/identity
- [x] 1.1 Add immutable canonical content-blob representation and validation to the public canonical contract
  - Introduce an immutable, read-only content-blob value backed by a narrow byte-length, digest, and reader-opening source contract so large text, tool-result, and attachment payloads share storage without copying payload bytes.
  - Implement the field-to-slot mapping in design.md. Keep `ContentPart.FileData` separate from `FileRef` and preserve the exact canonical string bytes, including existing base64; keep references and their limits unchanged. Apply requiredness, mutual exclusion, kind and size checks, existing structured JSON validation, and tool-result variant checks to logical fields without tightening inline admission. Normalize refusals by sharing `Part.TextBlob` as `ContentPart.RefusalBlob` without opening the source.
  - Done when unit tests prove byte-exact inline/spilled JSON parity and round-tripping (including `file_data` with and without `file_ref`, and raw versus string tool output), original limit and presence errors, single-count payload accounting, pointer-shared cloning without opening sources, and materialization parity or an explicit read error.
  - _Requirements: 2.1, 2.2, 2.5, 3.1, 3.3, 4.3, 5.2_
  - _Boundary: SDK/public contract (ContentBlob)_
  - _Validation: `go test -count=1 ./pkg/aipapi/...`_

- [x] 1.2 (P) Build the process spill ledger and single-owner request spill session
  - Relocate and slim the proven bounded spill-file and in-flight logical byte ledger mechanics into a dedicated core spill package with built-in safe defaults (64 KiB fragment threshold, 256 MiB process ledger cap, OS temporary directory).
  - Enforce owner-only file permissions (`0600` where supported), unpredictable non-identifying filenames, independent offset-zero refcounted readers for concurrent failover/racing, inline degradation on budget or disk allocation failure, Windows-safe deferred unlink, and path-free/content-free removal-failure diagnostics.
  - Done when unit and concurrency tests verify zero file creation below threshold, `0600` permissions and unpredictable names on spill, independent concurrent offset-zero reads, graceful inline fallback under budget exhaustion, and complete unlink cleanup with sanitized unlink-failure logging.
  - _Requirements: 2.1, 2.2, 2.3, 2.4, 2.5, 5.2_
  - _Boundary: core/spill (SpillSession, SpillLedger)_
  - _Validation: `go test -count=1 ./internal/core/spill/...`_

- [x] 1.3 (P) Migrate JSON preflight and canonical request-identity hashing to bounded streaming
  - Switch shared frontend JSON preflight from token-allocating standard decoding to the existing streaming JSON shape scanner while preserving exact error classification and limit enforcement.
  - Replace full-request JSON marshaling in deterministic canonical request-identity derivation with incremental streaming hashing over both inline text and spill-backed content blobs, and cache the derived identifier once per request.
  - Done when differential tests confirm identical preflight error classes and counts across chunk boundaries and bit-for-bit identical canonical identity digests for inline versus spilled requests with zero payload-sized buffer allocations.
  - _Depends: 1.1_
  - _Requirements: 3.3, 4.1, 4.2, 5.4_
  - _Boundary: core/diag, frontend preflight (StreamingPreflight, StreamingCallIdentity)_
  - _Validation: `go test -count=1 ./internal/core/jsonshape/... ./internal/plugins/frontends/jsonguard/... ./internal/core/diag/...`_

- [ ] 2. Core canonical pipeline optimizations, metering checkpoints, and blob-aware agentic features
- [ ] 2.1 Prepare frontend HTTP ingress and protocol decoders for two-phase streaming capture and spilling
  - With spill storage supplied through the internal test composition, make the shared create pipeline the sole lexical owner of the spill session. Stream identity and gzip through bounded preflight before acquiring one decode permit after EOF; drop raw ingress buffers after decode, preserving active raw-traffic capture.
  - Add support to all bundled JSON create decoder paths for spilling eligible payload fields at or above 64 KiB and leaving smaller fields inline, with exact inline fallback when spill storage is unavailable or exhausted. Use OpenResponses `input_file.file_data` for real above-threshold attachment coverage, and verify that existing reference limits remain unchanged. Production mounts must not supply a canonical spill session yet.
  - Done when decoder/pipeline tests with injected spill storage prove the threshold, bounded-memory identity/gzip decode, HTTP error/auth/QoS ordering, exact fallback and cleanup on success/error/cancellation, and a production-composition test proves the live canonical executor still receives inline fields for an above-threshold request.
  - _Depends: 1.1, 1.2, 1.3_
  - _Requirements: 1.1, 1.2, 2.1, 2.2, 2.3, 2.4, 4.1, 5.4_
  - _Boundary: frontend plugins (StreamingDecode, frontendpipe)_
  - _Validation: `go test -count=1 ./internal/plugins/frontends/...`_

- [ ] 2.2 (P) Make metering checkpoints Call-free after pre-open accounting and widening
  - Compute ingress quantities and a deterministic integrity fingerprint (streaming over inline and spill-backed blobs) during pre-open checkpoint capture and widening verification, then clear any retained request payload from frontend and backend ingress snapshots before provider open.
  - Done when checkpoint and runtime metering tests prove identical public quantities, journal facts, and widening rejection semantics with zero request payload retained in checkpoint holders after provider open.
  - _Depends: 1.1, 1.3_
  - _Requirements: 1.1, 4.4_
  - _Boundary: core/metering (CallFreeCheckpoints)_
  - _Validation: `go test -count=1 ./internal/core/metering/... ./internal/core/runtime -run 'Test.*Metering|Test.*Checkpoint|Test.*Widen'`_

- [ ] 2.3 (P) Enable streaming blob support across built-in agentic coding UX features and local token counting
  - Extend secret guarding and path virtualization to scan spill-backed content fragments in overlapping bounded chunks (preserving cross-chunk match accuracy), leaving unmatched blobs untouched in storage and writing redacted or rewritten fragments to new spill slices without full heap materialization.
  - Extend compaction fact extraction to reuse precomputed blob digests and lengths, compaction continuity delta extraction and proxy memory extraction to read bounded snippets synchronously before detaching background work, and local token counting to count from streaming blob readers.
  - Done when differential and chunk-boundary tests confirm bit-for-bit parity between inline and spill-backed requests across secret redaction/quarantine/denial, path rewriting, compaction fingerprinting and delta extraction, proxy memory capture, and token counting without materializing unchanged multi-megabyte blobs or retaining request spill handles in detached workers.
  - _Depends: 1.1, 1.2_
  - _Requirements: 3.1, 3.2, 3.3_
  - _Boundary: feature plugins, compaction & tokenizers (BlobAwareAgenticFeatures)_
  - _Validation: `go test -count=1 ./internal/plugins/features/secretguard/... ./internal/plugins/features/pathvirtualization/... ./internal/plugins/features/compactioncontinuity/... ./internal/plugins/features/proxymemory/... ./internal/compactionfacts/... ./internal/infra/compactiondetect/... ./internal/infra/tokenizers/tiktoken/...`_

- [ ] 2.4 Eliminate redundant runtime cloning and release post-commit request baselines in the core executor
  - Treat immutable payload buffers as copy-on-write across preparation and attempt derivation, skip defensive full-call cloning when extension stages or conversation views are unoccupied, and stop cloning multiple full requests during stream terminalization.
  - Pre-extract bounded ingress metadata (such as ingress tool names for tool-name correction) and release retained request baselines immediately upon first-visible-event commitment unless an active post-commit continuation policy (agent loop guard or interleaved thinking) is armed, retaining a single shared spill-backed baseline when continuation is active.
  - Done when runtime lifecycle and continuation tests confirm preserved failover, agent loop guard continuation, interleaved thinking, and tool-name correction behavior with retained streaming baselines released upon commitment.
  - _Depends: 1.1, 2.2_
  - _Requirements: 1.2, 3.1, 4.3, 4.5, 5.2_
  - _Boundary: core/runtime (UnifiedExecutorLifecycle)_
  - _Validation: `go test -count=1 ./internal/core/runtime/...`_

- [ ] 3. Streaming upstream backend delivery and connector boundary
- [ ] 3.1 Stream serialized provider JSON request bodies on essential HTTP and compatible backends
  - Create a shared streaming JSON body writer supporting a zero-goroutine pooled buffer fast path for small inline requests, an O(1)-memory counting and hashing pass for exact content-length and FS1 prepared-send pre-send digests when spilled blobs are present, and a cancellation-safe joined pipe body with replayable body reopening for credential rotation and retries.
  - Integrate streaming JSON request encoding into OpenAI Responses, OpenAI Chat, OpenAI-compatible, OpenResponses-compatible, and Anthropic Messages backends so inline and spill-backed fragments stream upstream with identical wire bytes and prompt-cache stability.
  - Done when backend wire, fuzz, failover, credential-rotation, and FS1 prepared-send tests confirm byte-identical JSON output, exact content-length and pre-send digests, zero goroutine leaks on cancellation, and independent offset-zero replay across failover and parallel races.
  - _Depends: 1.1, 1.2_
  - _Requirements: 1.1, 3.4, 5.1, 5.2, 5.3, 5.4_
  - _Boundary: backend plugins (StreamingBackendEncoder)_
  - _Validation: `go test -count=1 ./internal/plugins/backends/protocols/streamjson/... ./internal/plugins/backends/openairesponses/... ./internal/plugins/backends/openailegacy/... ./internal/plugins/backends/openaicompat/... ./internal/plugins/backends/openresponsescompat/... ./internal/plugins/backends/protocols/anthropicmessages/...`_

- [ ] 3.2 (P) Support spill-backed content on SDK-struct backends and out-of-process executable connectors
  - Materialize spill-backed fragments cleanly at the adapter boundary for Bedrock, Gemini SDK calls, and the out-of-process backend connector invocation bridge, dropping transient materialized strings as soon as upstream dispatch completes so post-open streaming heap stays bounded.
  - Done when adapter and connector bridge contract tests verify complete content delivery for spill-backed requests across Gemini, Bedrock, and executable connectors without changing the connector wire ABI.
  - _Depends: 1.1_
  - _Requirements: 3.4, 3.5, 5.2_
  - _Boundary: backend plugins, SDK connector bridge (ConnectorBlobBridge)_
  - _Validation: `go test -count=1 ./internal/plugins/backends/bedrock/... ./internal/plugins/backends/protocols/geminigenerate/... ./pkg/aipsdk/backendplugin/...`_

- [ ] 4. Dual-path retirement, host composition, and end-to-end unified verification
- [ ] 4.1 Remove dual-path wire execution from frontends, core runtime, and OpenAI-compatible backends
  - Delete frontend candidate gates, protocol proof compilers, and wire response bridges, keeping shared response encoders on the single canonical path.
  - Delete the parallel wire executor, wire assessor, wire attempt-open path, wire billing/metering/compaction/session-classification twins, and backend wire open/proof/replay layers so all JSON create traffic executes exclusively through the unified canonical path.
  - Done when all affected frontend, runtime, metering, and backend packages compile and pass tests with zero remaining wire-bypass execution branches.
  - _Depends: 2.1, 2.2, 2.3, 2.4, 3.1, 3.2_
  - _Requirements: 1.1, 1.2, 1.5_
  - _Boundary: frontend plugins, core/runtime, backend plugins (DualPathRetirement)_
  - _Validation: `go test -count=1 ./internal/plugins/frontends/... ./internal/core/runtime/... ./internal/core/execbackend/... ./internal/core/modelregistry/... ./internal/plugins/backends/openaicompat/...`_

- [ ] 4.2 Delete the retired large-body package, configuration subtree, metrics, codegen hooks, and obsolete wire tests
  - Delete the legacy `largebody` package, `server.large_payload_fast_path` configuration and reload policy (ensuring strict YAML rejection on startup and reload with last-good preservation), `aip_large_payload_*` Prometheus metrics, frontend mount large-payload capability fields, wire-eligibility plane codegen and manifest annotations, wire-only architecture ratchets, obsolete Enterprise wire-only test fixtures, and retired fast-path operator documentation.
  - Prepare the process-owned spill ledger in host process services and the existing standard HTTP mount composition without yet enabling live canonical spilling. Refresh existing quality/codegen scripts and baseline metadata.
  - Done when startup/reload config tests confirm strict rejection of `server.large_payload_fast_path` with last-good preservation on reload, `aip_large_payload_*` metrics and large-payload mount fields are absent, `make quality-checks` passes, and no production references to `largebody` remain.
  - _Depends: 4.1_
  - _Requirements: 1.3, 1.4, 1.5, 2.3_
  - _Boundary: SDK mount options, stdhttp, config/wiring, metrics, codegen, archtest (DualPathRetirement)_
  - _Validation: `make quality-checks && go test -count=1 ./pkg/aipsdk/... ./internal/stdhttp/... ./internal/core/config/... ./internal/core/configreload/... ./internal/infra/metrics/... ./internal/infra/runtimebundle/... ./internal/archtest/... ./enterprise/internal/compose/...`_

- [ ] 4.3 Verify parity and activate canonical spilling in the standard host
  - Audit readers and writers of eligible fields across the live create path; each must be representation-neutral or receive inline materialization at an existing compatibility boundary. Do not activate if any consumer can turn a spilled field into empty content or bypass policy. Connect the process ledger to live ingress in the same delivered PR as wire-lane retirement, with no operator flag.
  - Run the host-level integration suite against the activated composition, asserting above-threshold payloads really spill. Cover all built-in agentic features (including secret guarding, path virtualization, continuation, reasoning preservation, tool repair, proxy memory, and session classification), text/tool-result/file payload fidelity, SDK and executable connector boundaries, cross-protocol translation, gzip, sequential failover, and parallel races on inline and spilled payloads. Compare scanner/rewriter outcomes and upstream bytes, and assert cleanup.
  - Retarget the large-payload benchmark suite to the unified canonical pipeline across 32 KiB, 1 MiB, 5 MiB, and 20 MiB (test-only raised limit) payloads to verify zero spill I/O below threshold, flat bounded live Go heap during active streaming, and end-to-end latency equal to or lower than the superseded dual wire lane.
  - Done when all end-to-end integration tests pass and recorded benchmarks demonstrate flat streaming live heap across 1–20 MiB, zero spill I/O below 64 KiB, and end-to-end latency <= the archived wire-lane baseline.
  - _Depends: 2.1, 2.2, 2.3, 2.4, 3.1, 3.2, 4.2_
  - _Requirements: 1.1, 1.2, 1.3, 1.4, 1.5, 2.1, 2.2, 2.3, 2.4, 2.5, 3.1, 3.2, 3.3, 3.4, 3.5, 4.1, 4.2, 4.3, 4.4, 4.5, 5.1, 5.2, 5.3, 5.4_
  - _Boundary: integration (frontend, core/runtime, features, backends, composition root)_
  - _Validation: `go test -count=1 -tags=integration ./internal/infra/runtimebundle/... ./internal/plugins/frontends/frontendpipe/... && go test -run=^$ -bench='UnifiedCanonical' -benchmem -benchtime=10x ./internal/plugins/frontends/frontendpipe/`_
