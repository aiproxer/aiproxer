# Design Document

## Overview
This design replaces AIProxer's dual request-handling architecture (canonical path plus optional `server.large_payload_fast_path` wire lane) with **one unified canonical request pipeline**. Every JSON create request across all frontends, encodings, delivery modes, and agentic coding features flows through `frontendpipe.ServeHTTP` → `runtime.Executor.Execute` → `Backend.Open` → `retryRecvStream`. Memory and latency efficiency move out of pipeline branching and into the single canonical data model and lifecycle: streaming JSON preflight via `jsonshape.Scanner`, automatic `ContentBlob` spilling above 64 KiB, streaming SHA-256 identity hashing, immutable copy-on-write sharing, pre-open Call-free metering checkpoints, post-commit baseline release, streaming feature scanners, and streaming upstream JSON encoding.

First consumers are all bundled HTTP frontends, essential/compatible in-process backends, out-of-process gRPC connectors, and all built-in agentic coding feature plugins. If spill storage or budget is unavailable, ingress and decoding degrade transparently to in-memory canonical strings under existing `MaxRequestBodyBytes` and `decodeqos` limits. Retired `server.large_payload_fast_path` YAML fails validation cleanly on startup and reload (preserving the last-good generation on reload).

### Goals
- Eliminate dual-path request execution (`ExecuteLargeBody`, `AssessLargeBody`, `openWireAttemptTx`, `OpenWire`, `CompileProof`, `WireEligibilitySummary`, `server.large_payload_fast_path`, `aip_large_payload_*`).
- Deliver flat O(1) live streaming heap across 1–20 MiB requests (including with `agentloopguard` continuation active) and end-to-end latency <= the retired wire lane, with zero spill I/O below 64 KiB.
- Work out of the box with 100% of built-in agentic coding UX features, cross-protocol translation, gzip, non-streaming, failover, and parallel races.

### Non-Goals
- Streaming chunked blobs over the gRPC connector ABI (V1 materializes at connector host boundary; deferred).
- Operator YAML knobs for custom spill directory/thresholds or proxy-managed spill file encryption (deferred).
- Spill-backed non-JSON multipart upload endpoints (deferred).
- Changing `MaxRequestBodyBytes`, billing money policy, or prompt-cache stability rules.

## Boundary Commitments

### This Spec Owns
- Additive immutable `aipapi.ContentBlob` contract, accessors, JSON marshaling parity, and mutual-exclusion validation in `pkg/aipapi`.
- Single-owner request spill storage (`internal/core/spill`) and process-owned `spill.Ledger` in `runtimebundle.ProcessServices`.
- Streaming `jsonshape.Scanner` preflight, 2-phase upload-then-admit streaming spill decode, streaming `diag.StableCallSum`, Call-free metering checkpoints, CoW/conditional cloning, and post-commit `recvTurnFacts` release.
- Streaming blob support in `secretguard`, `pathvirtualization`, `compactionfacts`, `compactioncontinuity`, `proxymemory`, `tiktoken`, essential HTTP backend streaming JSON writers (with exact `Content-Length`, `GetBody` via `option.WithMiddleware`, and FS1 pre-send digest), and connector boundary materialization.
- Complete deletion of `internal/core/largebody`, frontend wire profiles/candidates, runtime wire twins, `openaicompat` wire transport/proof, `server.large_payload_fast_path` config, `aip_large_payload_*` metrics, `FrontendMountOptions.LargePayload`, and `plane_catalog_generated.go` codegen.

### Out of Boundary
- Enterprise monetary rating, journal, and billing domain logic under `enterprise/` (only two wire-only compose tests are updated/removed).
- External connector wire ABI (`api/backendplugin/v1`) and connector subprocess protocols.
- New extension planes, new public `pkg/aipsdk` feature hooks, or new config subtrees.

### Allowed Dependencies
- `pkg/aipapi` stays stdlib-only (narrow `BlobSource` interface; concrete spill implementation stays in `internal/core/spill`).
- `internal/core/*` never imports plugins, provider SDKs, or `enterprise/`.
- Backend streaming JSON helpers live under `internal/plugins/backends/protocols/streamjson`; `openai-go/v3`, `anthropic-sdk-go`, `genai`, and `aws-sdk-go-v2` stay inside backend packages.

### Revalidation Triggers
- Any change to `pkg/aipapi.ContentBlob` serialization/validation, `retryRecvStream` post-commit release, `pkg/aipsdk/feature` manifest generation, FS1 `PreparedSend` pre-send hashing, or `metering/checkpoint` fingerprinting requires re-running `kiro-validate-design` and affected contract suites.

## Architecture

### Seams Reused
- `internal/core/jsonshape.Scanner` — replaces `encoding/json.Decoder.Token` inside `jsonguard` and frontend ingress.
- `internal/plugins/frontends/reqbody.WithReader` — single gzip + `MaxBytesReader` ingress choke point.
- `internal/core/spill` — narrow relocation of proven `0600` spill-file, refcounted-reader unlink, and ledger primitives (formerly `largebody/{spill,spool}.go`) owned by `runtimebundle.ProcessServices`.
- `secretguard.LogicalFragment`, `pathvirtualization/rewrite.callWalker`, `compactionfacts` — existing per-fragment seams extended for `ContentBlob` readers.
- Stainless `option.WithRequestBody("application/json", io.Reader)` + `option.WithMiddleware` — existing SDK seams in `openai-go/v3` and `anthropic-sdk-go` to stream bodies while setting `req.ContentLength` and `req.GetBody`.
- New public seam: `aipapi.ContentBlob` + `BlobSource` (justified by Req 2.2, 3.1–3.5: no existing `pkg/aipapi` type represents spill-backed immutable content across frontend/core/feature/backend boundaries).

### Project Boundary Questions (AIProxer)
- **Core-owned or plugin-owned?** Spill lifecycle, streaming preflight/hashing, checkpointing, and post-commit release are core-owned; protocol codecs and streaming JSON writers stay in frontend/backend plugins; blob-aware scans stay in feature plugins.
- **New canonical concept, or adapter-specific behaviour?** `ContentBlob` is a provider-neutral canonical data representation in `pkg/aipapi`.
- **Streaming-first path preserved?** Yes; single streaming canonical path; non-streaming collects the same canonical event stream.
- **Provider SDK leakage avoided?** Yes; all vendor SDKs stay strictly inside `internal/plugins/backends/`.
- **No retry/failover after first client-visible output?** Yes; enforced identically, and post-commit release relies directly on this invariant.
- **Secure-session, diagnostics, or startup-security posture affected?** Yes — positively: spill files enforce `0600` + random filenames + sanitized unlink errors; `secretguard` scans every spilled fragment; retired config fails closed on startup/reload.

### Flow

```mermaid
sequenceDiagram
  participant C as Client
  participant FE as frontendpipe.ServeHTTP (sole spill owner)
  participant SP as spill.Session (refcounted readers)
  participant EX as runtime.Executor
  participant FT as Agentic Features
  participant BE as Backend.Open
  C->>FE: HTTP POST (identity or gzip)
  FE->>SP: Open lexical session (defer session.Close())
  FE->>FE: Phase 1 (no permit): reqbody.WithReader + jsonshape.Scanner -> spill >64 KiB
  FE->>FE: Phase 2 (under decodeqos permit): Decode -> *aipapi.Call (ContentBlob >=64 KiB)
  FE->>EX: Execute(ctx, call) via unchanged aipsdk.ExecutorView under holdalive
  EX->>FT: SecretGuard / PathVirt / Compaction (stream BlobSource)
  EX->>EX: Metering snapshot (quantities + SHA-256, drop Snapshot.Call)
  EX->>BE: Open(ctx, wireCall) -> streamjson (pooled buf <64 KiB; counted PipeBody + GetBody >=64 KiB)
  BE->>SP: Open() independent SectionReader per attempt / retry / race
  EX-->>FE: retryRecvStream (releases baselines on commit unless continuation armed)
  FE-->>C: WriteStream / WriteNonStream closes stream -> defer session.Close() unlinks spill
```

### Production Cutover

Slices 1–3 add the blob contract, decoder and consumer support, but production ingress still emits inline canonical fields. Exercise spilled calls in focused tests via an injected spill session; do not add an operator flag, activate canonical spill storage in production, or change legacy wire-lane eligibility during these slices. Slice 4 retires the wire lane and activates the standard host's canonical spill session together in the same delivered PR. Task 4.2 prepares the ledger and mount wiring; task 4.3 connects it to live ingress and proves the cutover before the slice is delivered.

Before activation, account for every reader or writer of an eligible field on the create path, including projections, validation, routing/capability facts, metering, feature and policy hooks, logging/persistence, and every routable backend or connector. Each must preserve the blob or read its logical value, or receive explicitly materialized inline content at an existing compatibility boundary. Never send a spill-backed call across an unconverted external SDK boundary. Read or materialization failure must follow the existing error path, not become an empty fragment or bypass policy. The cutover must prove both that pre-cutover production composition still emits inline fields and that the activated composition actually spills and preserves end-to-end behavior.

## File Structure Plan

### New Files
- `pkg/aipapi/content_blob.go` — `BlobSource` interface, immutable `ContentBlob`, accessor/materialization helpers.
- `internal/core/spill/ledger.go` — process-owned logical in-flight spill byte ledger (relocated & slimmed from `largebody/spool.go`).
- `internal/core/spill/session.go` — single-owner per-request `0600` temp file + capture buffer, refcounted independent `SectionReader` opener, Windows pending-delete, sanitized unlink notice.
- `internal/plugins/backends/protocols/streamjson/writer.go` — streaming JSON string-from-reader escaper, exact-length/SHA-256 counting pass, pooled small-body buffer, and cancellation-safe `PipeBody` + `GetBody`.

### Modified Files
- `pkg/aipapi/{parts,items,call,call_clone,limits}.go` — field-specific optional `*ContentBlob` slots, representation-neutral validation and `PayloadBytes()`, lossless `MarshalJSON`, pointer-shared `CloneCall`, and `MaterializeBlobs()`.
- `internal/core/diag/stable.go` — streaming canonical SHA-256 writer (`WriteCall` migrated from `largebody/identity.go`), streaming over `ContentBlob.Open()`, cached once on `call.ID`.
- `internal/plugins/frontends/{jsonguard/guard.go,reqbody/body.go,frontendpipe/pipe.go,frontendpipe/retained_body.go,sessionwire/sessionwire.go}` — `jsonshape.Scanner`-backed preflight; `reqbody.WithReader`; single unified `ServeHTTP` owning lexical `spill.Session`, 2-phase upload-then-admit decode, raw-traffic capture compatibility, and immediate raw-buffer release.
- `internal/plugins/frontends/{openairesponses,openailegacy,openresponses,anthropic,gemini}/decode.go`, `handler*.go`, & `mount.go` — streaming spill-aware decode for strings >= 64 KiB; remove `Profile` and `WireWrite*` hooks.
- `internal/core/metering/checkpoint/{capture,widening,snapshot}.go` & `internal/core/runtime/metering_checkpoint.go` — compute `Quantities` + 32-byte `BillableFingerprint` pre-open and clear `Snapshot.Call`; remove wire checkpoint twins.
- `internal/core/runtime/{executor,executor_prepare_request,executor_prepare_secure,executor_open_attempt,executor_recv_loop,recv_turn_facts,terminal_evidence,tool_name_correction,attempt_open_failure,billing_admission,executor_compaction,executor_config,core_ports,financial_attempt,secure_session_record_build}.go` — remove all wire branches/twins; skip unoccupied-stage clones; extract `ingressToolNames`; release `baseline`/`ingressCall`/`conversationFilteredBaseline` on commit unless continuation armed; stop cloning 3 `Call`s in `terminalFacts()`.
- `internal/plugins/features/{secretguard/logical_fragments.go,pathvirtualization/rewrite/rewrite.go,compactioncontinuity/*,proxymemory/*}`, `internal/compactionfacts/{builder,hash,facts}.go`, `internal/capabilityfacts/requirements.go`, `internal/infra/tokenizers/tiktoken/counter.go` — streaming chunked scan/rewrite (with cross-chunk overlap), digest/length reuse, and bounded snippet/token reads over `ContentBlob`.
- `internal/plugins/backends/{openairesponses,openailegacy,openaicompat,openresponsescompat,protocols/anthropicmessages,protocols/geminigenerate,bedrock}/*`, `internal/core/execbackend/backend.go`, `internal/core/modelregistry/admission.go`, `pkg/aipsdk/backendplugin/{items_wire,invocation_meta,call_bridge}.go` — streaming JSON request bodies + FS1 pre-send digest for OpenAI/Anthropic/compatible HTTP backends; boundary `MaterializeBlobs()` for Bedrock/Gemini-SDK/gRPC connectors; remove `OpenWire`/`WireBackend`.
- `pkg/aipsdk/factory.go`, `internal/stdhttp/{contract/http_input.go,mount.go}`, `internal/core/config/{model,validate}.go`, `internal/core/configreload/policy.go`, `internal/infra/metrics/bundle.go`, `internal/infra/runtimebundle/{build_executor,candidate_http,compile_generation,host_queries,process_services_types}.go`, `pkg/aipsdk/feature/{plane,plane_manifest}.go`, `scripts/{generate-feature-planes.go,quality-checks.sh,test-generate-feature-planes.sh,test-quality-checks.sh}`, `internal/archtest/{core_ownership,plane_report,plane_generator,overlay_measure}.go`, `internal/core/tokenaccounting/preflight/preflight.go`, `enterprise/internal/compose/financial_*_test.go`, `docs/runtime-config-reload.md` — remove config, metrics, `LargePayload` mount field, assessor wiring, `plane_catalog_generated.go` codegen, and wire tests; wire `spill.Ledger` in `ProcessServices`.

### Removed Files
- `internal/core/largebody/` (entire package, 26 prod + 51 test files)
- `internal/plugins/frontends/frontendpipe/{candidate,profile,proofmechanics,response_context}.go`, `internal/plugins/frontends/{openairesponses,openailegacy,openresponses}/profile.go`, `internal/plugins/frontends/sessionwire/session_input.go` (plus wire-only tests)
- `internal/core/runtime/{executor_execute_large_body,wire_route_model,executor_session_classification_wire}.go`, `internal/core/execbackend/wire.go`
- `internal/plugins/backends/openaicompat/{wire_open,wire_proof,wire_replay}.go`
- `internal/infra/runtimebundle/build_large_body_assessor.go`, `internal/infra/metrics/large_payload_prom.go`, `internal/core/config/large_payload_fast_path.go`, `internal/stdhttp/contract/large_payload_input.go`, `internal/featureplanegen/plane_eligibility_generator.go`, `internal/archtest/{largebody_boundaries,largebody_static_disposition_3_7_ratchet,wire_post_commit_boundary}_test.go`, `docs/large-payload-fast-path.md`

## Components and Interfaces

| Component | Package | Intent | Requirements |
|---|---|---|---|
| `ContentBlob` | `pkg/aipapi` | Immutable inline/spilled fragment handle, validation, zero-copy clone, edge materialization | 2.1, 2.2, 2.5, 3.1, 3.3, 4.3, 5.2 |
| `SpillSession` & `SpillLedger` | `internal/core/spill` | Process spill budget + lexical single-owner `0600` temp file with refcounted offset-0 readers | 2.1, 2.2, 2.3, 2.4, 2.5, 5.2 |
| `StreamingPreflight` & `StreamingDecode` | `internal/plugins/frontends/{jsonguard,reqbody,frontendpipe,*}` | 1-pass `jsonshape.Scanner` preflight + 2-phase upload-then-admit auto-spill decode for identity & gzip | 1.1, 1.2, 2.1, 2.2, 2.3, 2.4, 4.1, 5.4 |
| `StreamingCallIdentity` | `internal/core/diag` | Zero-marshal streaming SHA-256 canonical identity over inline and spilled blobs | 3.3, 4.2 |
| `UnifiedExecutorLifecycle` | `internal/core/runtime` | Single canonical executor, conditional cloning, post-commit release, zero wire forks | 1.1, 1.2, 1.5, 2.4, 3.1, 4.3, 4.5, 5.2 |
| `CallFreeCheckpoints` | `internal/core/metering/checkpoint` | Pre-open quantity/fingerprint capture; clears `Snapshot.Call` before `Open` | 1.1, 1.5, 4.4 |
| `BlobAwareAgenticFeatures` | `internal/plugins/features/*`, `internal/compactionfacts`, `internal/infra/tokenizers/tiktoken` | Windowed streaming scan/rewrite (`secretguard`, `pathvirtualization`), digest reuse (`compaction`), bounded reads (`proxymemory`, `tiktoken`) | 3.1, 3.2, 3.3 |
| `StreamingBackendEncoder` & `ConnectorBlobBridge` | `internal/plugins/backends/protocols/streamjson`, `internal/plugins/backends/*`, `pkg/aipsdk/backendplugin` | Pooled small-body + counted/replayable `PipeBody` (`Content-Length`, `GetBody`, FS1 digest); edge materialization for Bedrock/Gemini-SDK/gRPC | 1.1, 3.4, 3.5, 5.1, 5.2, 5.3, 5.4 |
| `DualPathRetirement` | `pkg/aipsdk`, `internal/stdhttp`, `internal/core/config`, `configreload`, `infra/metrics`, `infra/runtimebundle`, `pkg/aipsdk/feature`, `scripts/`, `archtest` | Clean deletion of wire lane, `server.large_payload_fast_path` strict rejection, metric/codegen cleanup | 1.1, 1.3, 1.4, 1.5 |

#### `ContentBlob` (`pkg/aipapi/content_blob.go`)
```go
type BlobSource interface {
	Len() int64
	SHA256() [32]byte
	Open() (io.ReadCloser, error)
}
type ContentBlob struct { src BlobSource } // immutable; pointer-shared in CloneCall
```
Each blob replaces exactly one existing payload field. There is no generic `Blob` whose destination a consumer must infer from the other populated fields.

| Existing field | Spill slot and eligible use | Stored bytes |
|---|---|---|
| `Part.Text` | `TextBlob` on text, refusal, and tool-result parts | Exact decoded canonical string bytes |
| `ContentPart.Text` | `TextBlob` on text, tool-result, and JSON-text parts | Exact decoded canonical string bytes; JSON text remains a string on the wire |
| `ContentPart.Refusal` | `RefusalBlob` on ordered refusal parts | Exact decoded canonical string bytes; normalization shares the handle from `Part.TextBlob` without opening it |
| `ToolResultItem.Output` | `OutputBlob` on ordinary tool results | Exact decoded canonical string bytes |
| `Part.Content`, `ToolResultItem.CustomOutput` | `ContentBlob` / `CustomOutputBlob` for structured tool-result output where that field is already allowed | Exact canonical raw JSON bytes, not a quoted string; preserve each field's existing canonical validation and serialization rules |
| `ContentPart.FileData` | `FileDataBlob` on `file_ref` items | Exact decoded `FileData` string bytes, including any base64 representation already present; do not decode or re-encode it |

- **Attachments**: `FileDataBlob` occupies `file_data`, never `file_ref`. Keep existing reference fields (IDs, URLs, and data URLs) and MIME/name metadata inline under their original limits. Do not recast references as file data to bypass a limit or change the canonical kind. Preserve the existing `FileRef`-or-`FileData` presence rule, including cases where both fields are legal. The OpenResponses decoder in `internal/plugins/protocols/openresponses/decode_content.go` already produces this canonical field from `input_file.file_data`; use that real ingress path for above-threshold attachment coverage. The 64 KiB spill threshold applies only to admitted payload bytes; it does not raise any limit.
- **Validation and access**: A populated slot is mutually exclusive with its corresponding inline value. Reject unsupported field/kind combinations and invalid handles. Apply each field's existing requiredness, byte limits, structured JSON checks, and tool-result variant rules to the logical value. Do not introduce stricter canonical grammar, depth, or size validation where the inline field lacks it; keep ingress preflight and serialization checks at their existing boundaries. For projections that must interpret raw JSON to change the value's representation, materialize at a fallible compatibility boundary before invoking an infallible projection; do not silently drop payloads on read failure. Give each slot equivalent length, SHA-256, and offset-zero reader access in either representation (for example `FileDataLen`, `FileDataSHA256`, `OpenFileData`). Blob length and digest describe the exact stored bytes; count that length once without reading the payload.
- **Serialization and lifetime**: Inline payloads use the standard JSON encoder and retain their original keys, types, escaping, and presence. Canonical capture uses `MarshalCallJSON` to materialize spill-backed payloads before encoding. Direct JSON encoding of a part with a populated handle fails with `ErrUnmaterializedContentBlob`. Unmarshal restores inline fields and clears handles for the fields it replaces. `MaterializeBlobs` produces equivalent inline content without mutating its input and propagates read failures. `CloneCall` shares the immutable handle and does not open the payload.
- **Ownership & State**: `frontendpipe.ServeHTTP` is the sole lexical owner of `spill.Session` (`defer session.Close()`); public `aipsdk.ExecutorView.Execute` signature is unchanged; `Session` tracks open `SectionReader` refcounts (deferring Windows unlink until `activeReaders == 0`) and returns `ErrSpillClosed` on any late `Open()` after `Close()`, so both late-exiting `parallel_race` losers and `holdalive.Wait` producers draining past `cancelDrainGrace` unwind safely without leaks or panics. Background/detached tasks (`compactioncontinuity`, `proxymemory`) synchronously extract bounded deltas/snippets via `io.LimitReader` before detaching and never retain request-scoped `ContentBlob`s. Built-in defaults: 64 KiB fragment threshold, 256 MiB process `SpillLedger`, OS temp dir.

#### `EncodedBody` & `PipeBody` (`internal/plugins/backends/protocols/streamjson/writer.go`)
- One deterministic `writeFn(w io.Writer) error` per backend flavor: when a call has no spilled blobs and stays below 64 KiB, encodes once into a pooled `bytes.Buffer` (zero goroutine overhead); when spilled blobs are present, runs an O(1)-RAM counting+SHA-256 pass (`io.MultiWriter(io.Discard, sha256)`) for exact `Content-Length` and FS1 `PreparedSend` pre-send digest, then attaches `option.WithRequestBody` + `option.WithMiddleware` setting `req.ContentLength` and a replayable `req.GetBody` backed by a cancellation-safe `PipeBody` (32 KiB buffer; `Close()` joins its single writer goroutine before returning).

## Error Handling
- **Spill allocation / budget failure**: Fail-open to inline `string` decode under existing `MaxRequestBodyBytes` and `decodeqos` limits (never fails an otherwise valid request).
- **Spill unlink failure on cleanup**: Emit sanitized error log (`reason=spill_remove_failed`, zero path/content/raw-error leakage); never alters completed stream outcome.
- **Invalid config (`server.large_payload_fast_path`)**: Fail-closed via strict YAML decoding on startup and reload; reload retains last-good generation.
- **Post-commit / failover**: Pre-output failures and credential rotations open fresh offset-zero `BlobSource.Open()` readers; post-commit output never retries/fails over and immediately drops unreferenced baselines.

## Testing Strategy
Follow Test Proportionality in `.kiro/steering/testing.md` (no standalone test tasks; each implementation task ships its tests):
- **Unit/Table tests**: `ContentBlob` validation/cloning/marshaling, `SpillSession` `0600`/refcount cleanup/budget fallback, `jsonshape.Scanner` preflight parity, streaming `StableCallSum` byte parity, Call-free checkpoint widening, post-commit release with/without `AgentLoopGuard` continuation.
- **Differential & boundary tests**: Chunk-boundary overlap parity for `secretguard` (redaction/quarantine/denial) and `pathvirtualization` (rewrite/no-match), `compactionfacts` inline-vs-spilled digest parity, `streamjson` JSON escaping and `Content-Length`/FS1 digest parity vs `encoding/json`.
- **Integration**: End-to-end HTTP create across OpenAI/Anthropic/Gemini/compatible + cross-protocol + gzip + failover + credential rotation + parallel race + `AgentLoopGuard` continuation + gRPC connector materialization + config startup/reload rejection of `server.large_payload_fast_path`.
- **Benchmarks**: Retargeted 32 KiB / 1 MiB / 5 MiB / 20 MiB unified-pipeline benchmarks proving flat live streaming heap, latency <= retired wire lane, and 0 spill I/O below 64 KiB.
- **Architecture checks**: Update existing generic rules (`core_ownership.go`, `plane_report.go`, `scripts/quality-checks.sh`); remove obsolete wire-only ratchets; add no new gate/ratchet per delivery freeze.

## Configuration
- `server.large_payload_fast_path` is **removed** from `ServerConfig` (`internal/core/config/model.go`) and reload policy (`internal/core/configreload/policy.go`). Strict YAML decoding rejects any config containing it.
- Automatic content spilling uses built-in safe defaults (64 KiB per-fragment threshold, 256 MiB process spill budget, OS temp dir) and requires zero operator configuration.
