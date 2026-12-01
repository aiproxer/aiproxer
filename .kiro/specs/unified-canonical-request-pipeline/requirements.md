# Requirements Document

## Introduction
AIProxer currently maintains two separate request-handling and execution paths for JSON inference traffic: the regular canonical pipeline and the default-off large-payload streaming fast path (`server.large_payload_fast_path`). Maintaining dual hot paths imposes substantial engineering overhead while failing AIProxer's core mission: every flagship agentic coding UX feature, cross-protocol translation, compressed requests, and non-streaming delivery bypass or block the secondary path, and even eligible requests incur higher end-to-end latency.

This specification defines a **single unified canonical request pipeline** that replaces the dual-path architecture completely. It brings streaming JSON validation, streaming identity hashing, copy-free content sharing, prompt post-open/post-commit memory release, streaming upstream request encoding, and transparent data-layer spill storage for large content fragments directly into the one canonical request path — working automatically out of the box with every protocol, encoding, delivery mode, and agentic coding UX feature, while cleanly retiring the legacy wire fast path, its configuration subtree, and its dedicated metrics.

## V1 Slice
- **Delivers**: One unified canonical request pipeline with automatic low-allocation processing and transparent spill-backed storage for large content fragments, full compatibility with all built-in agentic coding UX features and cross-protocol translation, and complete removal of the dual wire fast path, `server.large_payload_fast_path` configuration, and `aip_large_payload_*` metrics.
- **First consumer**: All bundled HTTP create frontends (OpenAI Responses, OpenAI Chat Completions, OpenResponses, Anthropic, Gemini, System One), essential and compatible in-process backends, out-of-process connectors, and all built-in agentic coding feature plugins running on the standard AIProxer host.
- **Safe degradation**: If ephemeral spill storage cannot be allocated or the process-wide in-flight spill budget is exhausted, the proxy falls back cleanly to in-memory canonical handling within existing body-size and decode-admission limits without failing valid requests. If an operator configuration still supplies the retired `server.large_payload_fast_path` subtree, startup and reload fail closed with a clear validation error while reload retains the last-good running generation.

## Deferred
- **Streaming spill transfer over the out-of-process connector ABI** — V1 materializes spill-backed fragments at the out-of-process connector boundary so existing external connectors work unchanged; chunked/streaming blob transfer across the connector protocol is deferred — follow-up: TBD.
- **Operator-configurable spill directory and threshold tuning knobs** — V1 applies safe built-in defaults (inline threshold, per-process spill budget, OS temporary directory) automatically without a new configuration block; explicit operator overrides for custom spill mount paths or ceilings are deferred until operational demand is demonstrated — follow-up: TBD.
- **Application-layer encryption of ephemeral spill files** — V1 enforces owner-only permissions (`0600` where supported), unpredictable filenames, and immediate unlink cleanup, relying on host volume encryption for at-rest protection; proxy-managed per-request AEAD encryption of spill files is deferred — follow-up: TBD.
- **Spill-backed non-JSON / multipart binary ingress** — V1 covers JSON create request payloads; streaming spill storage for non-JSON multipart media endpoints is deferred — follow-up: TBD.

## Boundary Context
- **In scope**: Unifying all JSON create request handling into the single canonical pipeline; transparent spill-backed representation for large canonical content fragments; streaming JSON preflight and identity derivation; zero-copy sharing of unchanged fragments across pipeline stages; prompt post-open and post-commit memory release; streaming upstream JSON encoding for in-process backends; streaming blob support across built-in agentic coding UX features; boundary materialization for out-of-process connectors; clean retirement of the legacy dual wire fast path, `server.large_payload_fast_path` config, `aip_large_payload_*` metrics, and wire-eligibility metadata.
- **Out of scope**: Changing default `max_request_body_bytes` or protocol content limits; modifying billing rating, settlement, or Enterprise money policy; weakening JSON safety, secret scanning, capability negotiation, or prompt-cache byte stability; adding pairwise protocol translators; changing the out-of-process connector wire ABI.
- **Adjacent expectations**: Existing decode-admission QoS, outer HTTP authentication and media-type checks, B2BUA A-leg/B-leg lineage, immutable config-reload publication, and no-failover-after-first-output invariants remain authoritative. Bulk removal of legacy wire-lane files may span multiple staged delivery slices or a maintainer-authorized change-size override.
- **Boundary ownership**: Public canonical contract, core orchestration/metering/diagnostics, frontend adapters, built-in feature plugins, in-process backend adapters, connector host bridge, config/metrics/composition, and docs.
- **Revalidation triggers**: Public canonical contract changes, routing/A-leg override semantics, B2BUA continuity, extension-plane metadata/codegen, and billing/metering attachment seams.

## Requirements

### Requirement 1: Single Unified Canonical Pipeline and Dual-Path Retirement
**Objective:** As an AIProxer maintainer and operator, I want all JSON inference traffic to execute through one canonical request pipeline with the legacy wire fast path cleanly removed, so that there is only one hot path to reason about, test, and maintain.

#### Acceptance Criteria
1. The proxy shall process every JSON create request across all supported frontend protocols, content encodings, and streaming or non-streaming delivery modes through a single canonical request pipeline without routing requests into a separate wire-bypass execution path.
2. When processing any request on the unified pipeline, the proxy shall preserve existing outer HTTP method, authentication, media-type, path-matching, body-size ceiling, decode-admission, B2BUA lineage, and no-failover-after-first-visible-output guarantees.
3. When an operator supplies `server.large_payload_fast_path` in configuration at startup, the proxy shall reject the configuration with a validation error identifying the unsupported configuration key.
4. When an operator supplies `server.large_payload_fast_path` during a live configuration reload, the proxy shall reject the candidate generation and keep serving traffic on the last-good generation.
5. The proxy shall stop exposing retired `aip_large_payload_*` diagnostic metrics and wire-lane fast-path capability or eligibility surfaces.

### Requirement 2: Automatic Bounded-Memory Content Spilling and Cleanup
**Objective:** As an operator running concurrent multi-megabyte agentic sessions, I want large request content fragments to spill transparently to ephemeral storage with strict confidentiality and cleanup guarantees, so that heap usage stays bounded automatically without manual mode flags.

#### Acceptance Criteria
1. While every decoded content fragment in a request is smaller than the inline memory threshold, the proxy shall keep those fragments inline in memory and create no temporary spill files.
2. When a decoded request contains one or more content fragments at or above the inline memory threshold (including text prompts, tool results, file payloads, or compressed request bodies after decompression), the proxy shall store those fragment payloads in request-scoped ephemeral spill storage and retain only bounded metadata (length and integrity digest) in memory.
3. If ephemeral spill storage cannot be allocated or the process-wide in-flight spill budget is exhausted, then the proxy shall fall back to in-memory canonical handling within existing body-size and decode-admission limits without failing an otherwise valid request.
4. When a request completes, fails before provider output, or is canceled by the client, the proxy shall release and unlink every ephemeral spill file owned by that request and emit a bounded error diagnostic containing no file path, request content, or raw filesystem error if removal fails.
5. The proxy shall create ephemeral spill files with owner-only permissions (`0600` where supported by the operating system) and unpredictable filenames containing no user, tenant, session, model, or prompt identifiers, and shall prevent spill data or paths from leaking across tenant boundaries or into logs, traces, metrics, or client responses.

### Requirement 3: Seamless Compatibility With Agentic Coding UX Features and All Protocols
**Objective:** As a coding-agent user, I want all proxy UX, safety, continuity, and cross-protocol translation features to work automatically on large requests without disabling memory optimization or altering session semantics.

#### Acceptance Criteria
1. Where any combination of built-in agentic coding features is enabled (including secret guarding, path virtualization, agent loop guard, interleaved thinking, compaction continuity, edit precision, reasoning preservation, tool-call repair, tool-name correction, PowerShell heredoc repair, proxy memory, model system prompts, conversation view steering, pre-request policy, session classification, and downstream cache affinity), the proxy shall apply them identically to inline and spill-backed requests without disabling optimization or changing observable behavior.
2. When secret guarding or path virtualization inspects a spill-backed content fragment, the proxy shall evaluate the full fragment incrementally across chunk boundaries and produce exact redaction, quarantine, denial, or path-rewrite results without materializing unchanged large fragments into full heap strings.
3. When compaction continuity or deterministic request-identity derivation runs on a request containing spill-backed fragments, the proxy shall produce digests and fingerprints bit-for-bit identical to inline canonical handling without materializing full payloads into memory.
4. When a request translates across different frontend and backend protocol families (such as OpenAI, Anthropic, Gemini, or compatible variants), the proxy shall preserve exact canonical fidelity, explicit capability negotiation, and prompt-cache byte stability on unchanged history for both inline and spill-backed fragments.
5. Where an out-of-process executable backend connector handles a request containing spill-backed fragments, the proxy shall transparently deliver the complete canonical content across the connector boundary without requiring connector-side spill support in V1.

### Requirement 4: Low-Allocation Request Processing and Prompt Memory Release
**Objective:** As an operator scaling concurrent requests, I want unnecessary transient allocations and post-open heap retention eliminated across the unified pipeline, so that GC pressure and live heap remain tightly bounded during long LLM streams.

#### Acceptance Criteria
1. While reading and prevalidating an incoming JSON request body, the proxy shall enforce UTF-8, JSON grammar, depth, token, string, key, and container limits incrementally in bounded memory rather than allocating a payload-sized token buffer.
2. When deriving a deterministic canonical request identifier for a request without a caller-supplied ID, the proxy shall compute the canonical digest incrementally without serializing the entire request into an in-memory byte buffer.
3. While advancing a request through preparation, feature stages, and per-candidate negotiation, the proxy shall share unchanged content fragments and tool schemas without duplicating payload bytes per stage or cloning for unoccupied extension stages.
4. Once pre-open ingress counting, widening checks, and metering fact persistence complete, metering checkpoints shall retain only bounded quantities and integrity fingerprints rather than holding request payloads in memory for the remainder of the turn.
5. Once client-visible output commits an attempt, the proxy shall release retained request baselines from memory immediately unless an active post-commit continuation policy requires turn continuation, in which case retained large fragments shall remain spill-backed in bounded heap until the turn closes.

### Requirement 5: Streaming Upstream Delivery, Failover Replay, and Performance Envelope
**Objective:** As an operator and user, I want large requests streamed upstream with independent pre-output failover replay and faster end-to-end performance than the retired dual wire lane.

#### Acceptance Criteria
1. When sending a request to an essential in-process or compatible protocol backend, the proxy shall stream the serialized provider JSON body incrementally from canonical inline and spill-backed fragments without allocating a full re-serialized request buffer in memory.
2. When a pre-output failure triggers sequential failover or when parallel candidate racing opens multiple attempts concurrently, each attempt shall read spill-backed content from an independent offset-zero view without re-reading the client request or corrupting sibling attempts.
3. While serving multi-megabyte streaming requests (1 MiB to 20 MiB under raised test limits), the unified pipeline shall maintain bounded live Go heap during active streaming that does not scale linearly with payload size and shall achieve end-to-end latency equal to or lower than the retired dual wire lane.
4. While serving ordinary requests below the inline spill threshold, the unified pipeline shall perform zero spill file I/O and introduce no material latency or allocation regression compared to prior regular canonical handling.
