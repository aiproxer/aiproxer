package openresponsescompat

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// resolveModel returns the wire model for the request from the route candidate.
func resolveModel(cand routing.AttemptCandidate) string {
	return strings.TrimSpace(cand.Primary.Model)
}

// isPrefixedWireType reports whether a discriminator is a vendor-prefixed
// extension type (containing ':' or '/'), matching the pinned profile policy.
func isPrefixedWireType(t string) bool {
	return strings.Contains(t, ":") || strings.Contains(t, "/")
}

// representableContentPartKind reports whether a canonical content part can be
// encoded to the pinned profile by the production request codec without silent
// semantic loss. Inline file_data (input_file), video references
// (input_video), and opaque prefixed extension content parts are representable;
// every other kind is rejected before any HTTP round trip rather than being
// silently text-mapped.
func representableContentPartKind(k aipapi.ContentPartKind) bool {
	switch k {
	case aipapi.ContentPartText, aipapi.ContentPartImageRef, aipapi.ContentPartRefusal,
		aipapi.ContentPartFileRef, aipapi.ContentPartVideoRef, aipapi.ContentPartExtension:
		return true
	}
	return false
}

// plaintextBridgeEnabled reports whether this instance opted in to
// ID-less plaintext bridging (both gates; see
// Config.AllowIDLessReasoningBridge).
func plaintextBridgeEnabled(spec BackendSpec) bool {
	if !spec.AllowIDLessReasoningBridge {
		return false
	}
	_, ok := spec.Caps[aipapi.CapabilityReasoningReplay]
	return ok
}

// plaintextReplaySupportForCall is the per-call replay declaration for
// plaintext dialects: an opted-in instance claims the chat/anthropic
// dialects only when every part of that dialect in the call is
// bridgeable under the shared protocol predicate
// (openresponses.PlaintextBridgeDialectsForCall), mirroring
// openaicaps.ResponsesReplaySupportForCall narrowing. Tool-result
// reasoning (any dialect) withholds every claim under that
// predicate. Admission and the encoder share this predicate, so a claim
// is never made for a call the encoder would reject.
func plaintextReplaySupportForCall(call aipapi.Call, spec BackendSpec) aipapi.ReasoningReplaySupport {
	if !plaintextBridgeEnabled(spec) {
		return aipapi.ReasoningReplaySupport{}
	}
	return aipapi.ReasoningReplaySupport{Dialects: proto.PlaintextBridgeDialectsForCall(call)}
}

// plaintextDialectSupportForCall extends the static dialect declaration
// with per-call item-dialect aliases for the claimed plaintext dialects.
// A standalone reasoning item derives both a reasoning-dialect and an
// item-dialect requirement (see DeriveProtocolRequirements), so the
// item facet must be claimed under the same per-call predicate for
// admission and the encoder to agree on standalone history too.
// Embedded reasoning parts derive no item-dialect requirement and are
// unaffected. Exact-dialect declarations stay static, unchanged.
func plaintextDialectSupportForCall(call aipapi.Call, spec BackendSpec) aipapi.DialectSupport {
	return plaintextDialectSupportForReplay(spec, plaintextReplaySupportForCall(call, spec))
}

func plaintextDialectSupportForReplay(spec BackendSpec, replay aipapi.ReasoningReplaySupport) aipapi.DialectSupport {
	ds := spec.DialectSupport
	if plaintextBridgeEnabled(spec) {
		// On an opted-in instance a plaintext dialect is satisfiable
		// only through the bridge predicate above, never through a
		// static declaration: narrow static plaintext declarations
		// away so an unbridgeable call cannot be admitted on the
		// static claim and then fail in the encoder. Non-opted
		// instances keep their static declarations, which govern
		// the standalone legacy reasoning encoding.
		ds.ItemDialects = slices.DeleteFunc(slices.Clone(ds.ItemDialects), func(dr aipapi.DialectRequirement) bool {
			return proto.IsPlaintextBridgeDialect(dr.Dialect)
		})
		ds.ReasoningDialects = slices.DeleteFunc(slices.Clone(ds.ReasoningDialects), func(dr aipapi.DialectRequirement) bool {
			return proto.IsPlaintextBridgeDialect(dr.Dialect)
		})
	}
	if len(replay.Dialects) == 0 {
		return ds
	}
	out := ds
	out.ItemDialects = append([]aipapi.DialectRequirement(nil), ds.ItemDialects...)
	for _, d := range replay.Dialects {
		out.ItemDialects = append(out.ItemDialects, aipapi.DialectRequirement{
			Kind:    "item",
			Dialect: string(d),
		})
	}
	return aipapi.NormalizeDialectSupport(out)
}

// isExactReasoningDialect reports whether an embedded reasoning part's
// dialect carries the exact-field reasoning item form the OpenResponses
// encoder expands losslessly (Responses or OpenResponses item v1).
// Foreign-dialect embedded reasoning stays fail-closed.
func isExactReasoningDialect(d aipapi.ReasoningDialect) bool {
	switch aipapi.NormalizeReasoningDialect(d) {
	case aipapi.ReasoningDialectOpenAIResponsesItemV1, aipapi.ReasoningDialectOpenResponsesItemV1:
		return true
	}
	return false
}

// checkRepresentable validates that an item-authority call can be encoded to
// the pinned profile without silent semantic loss and within configured
// request limits. It must run before any HTTP round trip.
func checkRepresentable(id string, call aipapi.Call, limits RequestLimits) error {
	if len(call.Items) > limits.MaxItems {
		return fmt.Errorf("%s: %w", id, limitError("request_items", len(call.Items), limits.MaxItems))
	}
	var extensionBytes int
	for i, item := range call.Items {
		switch item.Kind {
		case aipapi.ItemKindMessage:
			if len(item.Content) > limits.MaxContentParts {
				return fmt.Errorf("%s: %w", id, limitError(fmt.Sprintf("request_items[%d].content_parts", i), len(item.Content), limits.MaxContentParts))
			}
			for j, cp := range item.Content {
				if !representableContentPartKind(cp.Kind) {
					return fmt.Errorf("%s: %w: message item %d content part %d kind %q cannot be encoded to the OpenResponses profile", id, ErrUnrepresentable, i, j, cp.Kind)
				}
			}
		case aipapi.ItemKindToolResult:
			if item.ToolResult == nil {
				return fmt.Errorf("%s: %w: tool result item %d is missing data", id, ErrUnrepresentable, i)
			}
			if len(item.ToolResult.Parts) > limits.MaxContentParts {
				return fmt.Errorf("%s: %w", id, limitError(fmt.Sprintf("request_items[%d].content_parts", i), len(item.ToolResult.Parts), limits.MaxContentParts))
			}
			for j, cp := range item.ToolResult.Parts {
				if !representableContentPartKind(cp.Kind) {
					return fmt.Errorf("%s: %w: tool result item %d part %d kind %q cannot be encoded to the OpenResponses profile", id, ErrUnrepresentable, i, j, cp.Kind)
				}
			}
		case aipapi.ItemKindReasoning:
			if item.Reasoning == nil || item.Reasoning.Reasoning == nil {
				return fmt.Errorf("%s: %w: reasoning item %d is missing its payload", id, ErrUnrepresentable, i)
			}
		case aipapi.ItemKindExtension:
			if item.Extension == nil {
				return fmt.Errorf("%s: %w: extension item %d is missing its payload", id, ErrUnrepresentable, i)
			}
			if !isPrefixedWireType(item.Extension.Type) {
				return fmt.Errorf("%s: %w: extension item %d type %q is not vendor-prefixed", id, ErrUnrepresentable, i, item.Extension.Type)
			}
			extensionBytes += len(item.Extension.Data)
		case aipapi.ItemKindToolCall:
			if item.ToolCall == nil {
				return fmt.Errorf("%s: %w: tool call item %d is missing its payload", id, ErrUnrepresentable, i)
			}
		case aipapi.ItemKindItemReference, aipapi.ItemKindCompaction:
			// Portable wired forms; EncodeItem rejects structurally invalid data.
		default:
			return fmt.Errorf("%s: %w: item %d kind %q is not representable", id, ErrUnrepresentable, i, item.Kind)
		}
	}
	if len(call.Tools) > limits.MaxTools {
		return fmt.Errorf("%s: %w", id, limitError("request_tools", len(call.Tools), limits.MaxTools))
	}
	if extensionBytes > limits.MaxExtensionBytes {
		return fmt.Errorf("%s: %w", id, limitError("request_extensions", extensionBytes, limits.MaxExtensionBytes))
	}
	return nil
}

// checkRequirements verifies the call's complete protocol requirements are
// satisfied by this instance before any upstream work. It mirrors the routing
// admission rule so unsupported semantics fail with zero round trips even when
// Open is invoked directly.
func checkRequirements(id string, call aipapi.Call, spec BackendSpec) error {
	required := aipapi.DeriveProtocolRequirements(call)
	capList := make([]aipapi.Capability, 0, len(spec.Caps))
	for c := range spec.Caps {
		capList = append(capList, c)
	}
	replay := plaintextReplaySupportForCall(call, spec)
	ds := plaintextDialectSupportForReplay(spec, replay)
	supported := aipapi.ProtocolRequirements{
		Capabilities:       capList,
		ItemDialects:       ds.ItemDialects,
		ReasoningDialects:  ds.ReasoningDialects,
		CompactionDialects: ds.CompactionDialects,
		ExtensionTypes:     ds.ExtensionTypes,
	}
	if err := aipapi.MatchRequirements(required, supported, replay).Err(); err != nil {
		return fmt.Errorf("%s: %w: %v", id, ErrUnrepresentable, err)
	}
	return nil
}

// buildCreateRequest maps an item-authoritative canonical call to a
// schema-valid non-streaming create request body. It never forwards proxy IDs,
// sessions, native refs, or arbitrary call extension fields.
func buildCreateRequest(id string, spec BackendSpec, call aipapi.Call, cand routing.AttemptCandidate) ([]byte, error) {
	return buildCreateRequestBody(context.Background(), id, spec, call, cand, false)
}

// buildCreateRequestBody maps an item-authoritative canonical call to a
// schema-valid create request body. When stream is true the pinned profile's
// stream flag is set and the caller must negotiate SSE transport.
func buildCreateRequestBody(ctx context.Context, id string, spec BackendSpec, call aipapi.Call, cand routing.AttemptCandidate, stream bool) ([]byte, error) {
	body, err := buildCreateSkeleton(ctx, id, spec, call, cand, stream, nil)
	if err != nil {
		return nil, err
	}
	if err := validateRequestBodySize(id, int64(len(body)), spec.RequestLimits.MaxRequestBytes); err != nil {
		return nil, err
	}
	return body, nil
}

func prepareCreateRequest(ctx context.Context, id string, spec BackendSpec, call aipapi.Call, cand routing.AttemptCandidate, stream bool, fragments streamjson.Fragments) (*streamjson.EncodedBody, error) {
	measure := fragments.Measure()
	var itemLength func([]byte) (int, error)
	if fragments.Present() {
		itemLength = func(raw []byte) (int, error) {
			return measure.EncodedLen(ctx, raw)
		}
	}
	skeleton, err := buildCreateSkeleton(ctx, id, spec, call, cand, stream, itemLength)
	if err != nil {
		return nil, err
	}
	body, err := measure.Prepare(ctx, skeleton)
	if err != nil {
		return nil, err
	}
	if err := validateRequestBodySize(id, body.Len(), spec.RequestLimits.MaxRequestBytes); err != nil {
		body.Close()
		return nil, err
	}
	return body, nil
}

func validateRequestBodySize(id string, size int64, limit int) error {
	if limit <= 0 {
		limit = DefaultMaxRequestBytes
	}
	if size > int64(limit) {
		return fmt.Errorf("%s: %w", id, limitError("request_size", int(min(size, int64(math.MaxInt))), limit))
	}
	return nil
}

func buildCreateSkeleton(ctx context.Context, id string, spec BackendSpec, call aipapi.Call, cand routing.AttemptCandidate, stream bool, itemLength func([]byte) (int, error)) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	model := resolveModel(cand)
	if model == "" {
		return nil, fmt.Errorf("%s: %w: model is required", id, ErrUnrepresentable)
	}
	if !call.HasItemAuthority() {
		return nil, fmt.Errorf("%s: %w: legacy-authority call cannot be encoded to the OpenResponses profile", id, ErrUnrepresentable)
	}
	if len(call.Tools) == 0 {
		call.ToolChoice = aipapi.ToolChoice{}
	}
	// Bridge opted-in plaintext reasoning to ID-less OpenResponses
	// reasoning items before the gate/expansion pass, under the same
	// predicate admission claims. Unbridgeable plaintext parts (and
	// the bridged byte bound) fail closed here; foreign dialects that
	// are neither exact nor plaintext-bridge sources keep failing the
	// gate below.
	if plaintextBridgeEnabled(spec) {
		bridged, report, err := proto.BridgePlaintextReasoningCall(call)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: %v", id, ErrUnrepresentable, err)
		}
		if report.BridgedParts > 0 {
			slog.Default().LogAttrs(ctx, slog.LevelInfo, "openresponses_plaintext_reasoning_bridged",
				slog.String("backend", id),
				slog.Int("bridged_parts", report.BridgedParts),
				slog.Int("dropped_capsule_parts", report.DroppedCapsuleParts),
				slog.Int("cleared_item_ids", report.ClearedItemIDs))
		}
		call = bridged
	}
	// Gate embedded reasoning dialects during the single expansion
	// pass (exact-field dialects only; foreign dialects fail closed),
	// then validate and measure exactly the item stream finally
	// encoded (EncodeOutboundRequest's own expansion is then a no-op).
	expanded := make([]aipapi.Item, 0, len(call.Items))
	for i, item := range call.Items {
		if item.Kind == aipapi.ItemKindMessage {
			for j, cp := range item.Content {
				if cp.Kind == aipapi.ContentPartReasoning &&
					(cp.Reasoning == nil || !isExactReasoningDialect(cp.Reasoning.Dialect)) {
					return nil, fmt.Errorf("%s: %w: message item %d content part %d kind %q cannot be encoded to the OpenResponses profile", id, ErrUnrepresentable, i, j, cp.Kind)
				}
			}
		}
		parts, err := proto.ExpandMessageReasoningParts(item)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: item %d: %v", id, ErrUnrepresentable, i, err)
		}
		expanded = append(expanded, parts...)
	}
	call.Items = expanded
	if err := checkRepresentable(id, call, spec.RequestLimits); err != nil {
		return nil, err
	}

	// Measure per-item bytes inside the single outbound encode pass
	// instead of pre-encoding every item a second time; the hook
	// records the fully formatted limit/measure error (call-site
	// index = post-expansion sequence) and aborts the encode.
	var measureErr error
	itemIdx := 0
	measure := func(encoded []byte) error {
		if measureErr != nil {
			return measureErr
		}
		idx := itemIdx
		itemIdx++
		length := len(encoded)
		if itemLength != nil {
			measured, err := itemLength(encoded)
			if err != nil {
				// Measurement failures (request cancellation, spilled-blob
				// reads) keep their own identity; they are not semantic
				// unrepresentability verdicts.
				measureErr = err
				return measureErr
			}
			length = measured
		}
		if length > spec.RequestLimits.MaxItemBytes {
			measureErr = fmt.Errorf("%s: %w", id, limitError(fmt.Sprintf("request_items[%d]", idx), length, spec.RequestLimits.MaxItemBytes))
			return measureErr
		}
		return nil
	}

	body, err := proto.EncodeOutboundRequest(call, proto.OutboundEncodeOptions{
		Model:             model,
		Stream:            stream,
		IncludeExtensions: false,
		MeasureItem:       measure,
	})
	if measureErr != nil {
		return nil, measureErr
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %v", id, ErrUnrepresentable, err)
	}

	return body, nil
}
