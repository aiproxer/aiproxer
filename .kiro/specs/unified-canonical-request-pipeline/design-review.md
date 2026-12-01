# Design Validation Review (`kiro-validate-design` + `aip-cordis-v4`)

## Design Review Summary
The unified canonical pipeline design cleanly collapses AIProxer's 90k-LOC dual-path large-payload subsystem into one canonical request path backed by an immutable `pkg/aipapi.ContentBlob` data layer. An initial brownfield design validation identified three critical ownership/transport/admission issues (spill ownership transfer across public `ExecutorView.Execute`, `io.Pipe` unknown `Content-Length`/FS1 pre-send digest/credential-rotation replays, and `decodeqos` upload-vs-decode permit boundaries); all three have been resolved directly in `design.md`.

## Critical Issues Identified & Resolved During Validation (3/3 Closed)

### 1. Spill Session Ownership Across Public `aipsdk.ExecutorView.Execute` — RESOLVED
- **Concern**: Initial draft transferred `spill.Session` ownership from `frontendpipe.ServeHTTP` into `retryRecvStream.Close()`, which either breaks `aipsdk.ExecutorView.Execute`'s public signature or leaks spill files under custom/stub executors.
- **Impact**: High — repeats the exact ownership-transfer fragility that required the archived `large-payload-lifecycle-correctness` remediation spec.
- **Resolution Applied**: `frontendpipe.ServeHTTP` is now the **sole lexical owner** of `spill.Session` (`defer session.Close()`), backed by refcounted `SectionReader` cleanup (deferring Windows unlink until all active readers close, keeping late parallel-race losers safe). Background/detached features consume precomputed digests or bounded copied snippets, never request-scoped `ContentBlob` handles.
- **Traceability**: Req 1.2, 2.4, 2.5, 5.2
- **Evidence**: `design.md` ("Flow", "Components and Interfaces → `ContentBlob`").

### 2. Streaming Upstream JSON Unknown `Content-Length`, Replayability, and FS1 Pre-Send Digest — RESOLVED
- **Concern**: Initial draft streamed `io.Pipe` directly into `option.WithRequestBody`, leaving `ContentLength == -1` (chunked POST rejected by some OpenAI-compatible gateways), lacking `GetBody` for SDK retries / `openaicred` credential rotation, and incompatible with `openailegacy/financial_prepared_send.go`'s pre-send `canonicalPreparedSendDigest`.
- **Impact**: High — breaks FS1 financial prepared-send authorization and provider compatibility on retry/rotation.
- **Resolution Applied**: `streamjson` uses one deterministic `writeFn(w io.Writer) error` per backend flavor: below 64 KiB with no spilled blobs, encodes once into a pooled `bytes.Buffer` (zero goroutine spawn); with spilled blobs, runs an O(1)-RAM counting+SHA-256 pass (`io.MultiWriter(io.Discard, sha256)`) to obtain exact `Content-Length` and FS1 pre-send `RequestDigest`, then supplies a cancellation-safe `PipeBody` + replayable `GetBody`.
- **Traceability**: Req 1.2, 3.4, 5.1, 5.2, 5.4
- **Evidence**: `design.md` ("Components and Interfaces → `EncodedBody` & `PipeBody`").

### 3. Upload-vs-Decode `decodeqos` Permit Ordering & Raw Traffic Capture Parity — RESOLVED
- **Concern**: Initial draft merged streaming capture and decode without fixing where `decodeqos.TryAdmit` executes (risking slowloris permit starvation during upload) or how `TrafficPorts.Raw` consumes raw bytes when enabled.
- **Impact**: High — could regress DoS isolation (`decodeqos`) or silently break raw traffic capture.
- **Resolution Applied**: Explicit 2-phase ingress inside the single `ServeHTTP` path: Phase 1 (no permit held) runs `reqbody.WithReader` + `jsonshape.Scanner` into bounded `spill.Session` capture; Phase 2 (under ONE `decodeqos.TryAdmit` permit after EOF) runs route resolution and streaming `Spec.Decode` into `*aipapi.Call` with `ContentBlob` handles, feeding `TrafficPorts.Raw` only when active and dropping raw buffers immediately before `Executor.Execute`.
- **Traceability**: Req 1.2, 2.2, 2.3, 4.1
- **Evidence**: `design.md` ("Flow", "File Structure Plan").

## Design Strengths
- **Right abstraction layer (`VISION.md` aligned)**: Moving memory optimization from control-flow branching (`ExecuteLargeBody` / 28-plane eligibility census) into an immutable data-layer value (`ContentBlob`) plus canonical lifecycle cleanup automatically unlocks 100% of agentic coding UX features, cross-protocol translation, gzip, and non-streaming while deleting ~90k LOC of dual-path code.
- **Strong Cordis v4 ownership & proportionality**: One lexical spill owner (`ServeHTTP`), one process-owned `SpillLedger` (`ProcessServices`), bounded joined writer goroutine in `PipeBody`, zero new extension planes, zero new config subtrees, zero new architecture ratchets (respecting the delivery freeze), and `design.md` stays crisp at ~165 lines (well within the 300-line ceiling).

## Cordis v4 Rubric Assessment
- **Recurring leaks / duplicated ownership eliminated?** Yes — collapses dual executors, dual billing/metering/compaction/response twins, and dual spill ownership into existing single owners.
- **No new framework / DI / service locator?** Confirmed — stdlib-only `BlobSource` interface in `pkg/aipapi` and narrow private `internal/core/spill` + `streamjson` primitives.
- **External-effect boundaries honest?** Confirmed — pre-send FS1 digest completes before provider network send; post-commit release relies strictly on the no-failover-after-first-output invariant; unlink failure emits sanitized notice without revising stream outcome.

## Cutover and Attachment Revalidation

- **Premature activation (3.1, 3.2, 3.4, 3.5)**: The former task 2.1 emitted blobs before `secretguard/logical_fragments.go` and backend invocation paths had stopped reading inline fields directly. Slices 1–3 now leave production ingress inline. Task 4.3 activates spilling in the wire-retirement slice only with a complete consumer audit and end-to-end spill parity evidence.
- **Attachment field ambiguity (2.2, 3.4)**: `ContentPart.FileData` and `FileRef` are separate fields with separate limits. The design now binds the blob to `file_data`, defines its exact byte representation and presence rules, and requires parity through validation, JSON, materialization, and adapters.

## Final Assessment

Both findings are addressed in the revised design and task plan. This is a document-level review, not evidence that cutover passes. Requirements are unchanged; the revised design and tasks require approval before implementation.
