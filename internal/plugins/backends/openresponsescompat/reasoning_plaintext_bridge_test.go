package openresponsescompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func plaintextBridgeSpec3402() BackendSpec {
	spec := testSpec()
	caps := append([]aipapi.Capability{}, defaultCapabilities...)
	caps = append(caps, aipapi.CapabilityReasoningReplay)
	spec.Caps = aipapi.NewBackendCaps(caps...)
	spec.AllowIDLessReasoningBridge = true
	return spec
}

func plaintextBridgeCapabilityOnlySpec3402() BackendSpec {
	spec := plaintextBridgeSpec3402()
	spec.AllowIDLessReasoningBridge = false
	return spec
}

func plaintextBridgeCall3402(rp *aipapi.ReasoningPart) aipapi.Call {
	return aipapi.Call{
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenResponsesCreate,
			DeliveryMode:  aipapi.DeliveryModeNonStreaming,
			TransportMode: aipapi.TransportModeNonStreaming,
		},
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: rp},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
}

func TestPlaintextBridgeDeclaration_OptedInClaimsPerCall(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	be := NewBackend(spec)
	if be.ResolveReplaySupport == nil {
		t.Fatal("opted-in instance must resolve per-call replay support")
	}
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	got := be.ResolveReplaySupport(context.Background(), call, routing.AttemptCandidate{})
	if !slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) ||
		!slices.Contains(got.Dialects, aipapi.ReasoningDialectAnthropicThinkingV1) {
		t.Fatalf("opted-in bridgeable call must claim chat+anthropic, got %v", got.Dialects)
	}
	if err := checkRequirements("my-or", call, spec); err != nil {
		t.Fatalf("opted-in bridgeable call must satisfy requirements under the same predicate: %v", err)
	}
	if be.ResolveDialectSupport == nil {
		t.Fatal("opted-in instance must resolve per-call dialect support (item facet)")
	}
	ds := be.ResolveDialectSupport(context.Background(), call, routing.AttemptCandidate{})
	hasItemChat := false
	for _, dr := range ds.ItemDialects {
		if dr.Kind == "item" && dr.Dialect == string(aipapi.ReasoningDialectOpenAIChatTextV1) {
			hasItemChat = true
		}
	}
	if !hasItemChat {
		t.Fatalf("per-call dialect support must claim the chat item dialect for standalone items, got %+v", ds.ItemDialects)
	}

	opaqueCall := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	opaqueCall.Items[1].Content = append(opaqueCall.Items[1].Content,
		aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Opaque:  json.RawMessage(`{"blob":1}`),
		}})
	got = be.ResolveReplaySupport(context.Background(), opaqueCall, routing.AttemptCandidate{})
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) {
		t.Fatalf("one opaque-only part must withhold the chat claim, got %v", got.Dialects)
	}
}

func TestPlaintextBridgeDeclaration_OptOutNoClaimsRegression(t *testing.T) {
	t.Parallel()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	if err := checkRequirements("my-or", call, testSpec()); err == nil {
		t.Fatal("opt-out instance must keep rejecting foreign plaintext reasoning at requirements")
	}
	if _, err := buildCreateRequest("my-or", testSpec(), call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err == nil {
		t.Fatal("opt-out instance must keep rejecting foreign plaintext reasoning at the encoder gate")
	}
}

func TestPlaintextBridgeDeclaration_YAMLOptInViaCapabilityAndBool(t *testing.T) {
	t.Parallel()
	capsYAML := "capabilities: [streaming, tools, vision, documents, reasoning, parallel_tool_calls, ordered_items, assistant_phase, item_references, compaction, opaque_extensions, reasoning_replay]\n"

	// Capability alone: the capability reaches Caps, but no bridge resolvers
	// are installed and nothing is claimed.
	capOnly := mustBuild(t, "or-inst", minimalYAML+capsYAML)
	if _, ok := capOnly.Caps[aipapi.CapabilityReasoningReplay]; !ok {
		t.Fatal("YAML reasoning_replay capability must reach the backend caps")
	}
	if capOnly.ResolveReplaySupport != nil || capOnly.ResolveDialectSupport != nil {
		t.Fatal("capability-only YAML instance must not install bridge resolvers")
	}

	// Capability plus the bool: resolvers installed, both dialects claimed
	// for a bridgeable call.
	both := mustBuild(t, "or-inst", minimalYAML+capsYAML+"allow_idless_reasoning_bridge: true\n")
	if both.ResolveReplaySupport == nil {
		t.Fatal("YAML capability+bool instance must resolve per-call replay support")
	}
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"anthropic": {Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "deep thought", Signature: "sig"},
		"chat":      {Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := both.ResolveReplaySupport(context.Background(), plaintextBridgeCall3402(rp), routing.AttemptCandidate{})
			if !slices.Contains(got.Dialects, rp.Dialect) {
				t.Fatalf("YAML opted-in instance must claim %s for a bridgeable call, got %v", name, got.Dialects)
			}
		})
	}
}

func TestPlaintextBridgeDeclaration_CapabilityOnlyNoClaimsRegression(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeCapabilityOnlySpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	if err := checkRequirements("my-or", call, spec); err == nil {
		t.Fatal("capability-only instance must keep rejecting plaintext reasoning at requirements")
	}
	if _, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err == nil {
		t.Fatal("capability-only instance must keep rejecting plaintext reasoning at the encoder gate")
	}
}

func TestPlaintextBridgeEncoder_WireFixtureNoIDKey(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      "deep thought",
		Signature: "sig-secret-3402",
	})
	body, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err != nil {
		t.Fatalf("opted-in bridged call must encode: %v", err)
	}
	if strings.Contains(string(body), "sig-secret-3402") {
		t.Fatalf("anthropic signature bytes must never reach the wire: %s", body)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		t.Fatal(err)
	}
	var reasoningItem map[string]json.RawMessage
	for _, item := range input {
		if string(item["type"]) == `"reasoning"` {
			reasoningItem = item
		}
	}
	if reasoningItem == nil {
		t.Fatalf("no reasoning input item in %s", body)
	}
	if _, present := reasoningItem["id"]; present {
		t.Fatalf("bridged item must have no id key at all, got %s", reasoningItem["id"])
	}
	if _, present := reasoningItem["encrypted_content"]; present {
		t.Fatalf("bridged item must not carry encrypted_content: %s", reasoningItem)
	}
	var summary []map[string]any
	if err := json.Unmarshal(reasoningItem["summary"], &summary); err != nil {
		t.Fatalf("summary missing/invalid: %v", err)
	}
	if len(summary) != 1 || summary[0]["type"] != "summary_text" || summary[0]["text"] != "deep thought" {
		t.Fatalf("summary = %v, want exact bridged plaintext", summary)
	}
}

func TestPlaintextBridgeEncoder_StandaloneChatItemNoIDKey(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "standalone plan",
	})
	// Move the reasoning part into a standalone reasoning item (foreign item ID
	// must not leak onto the wire).
	call.Items[1].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}
	call.Items = append(call.Items[:1], aipapi.Item{
		Kind:   aipapi.ItemKindReasoning,
		ID:     "msg-foreign",
		Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "standalone plan",
		}},
	}, call.Items[1])
	body, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err != nil {
		t.Fatalf("standalone bridged call must encode: %v", err)
	}
	if strings.Contains(string(body), "msg-foreign") {
		t.Fatalf("foreign standalone item ID must never reach the wire: %s", body)
	}
	assertIDLessReasoningItem3402(t, body, "standalone plan")
	if err := checkRequirements("my-or", call, spec); err != nil {
		t.Fatalf("opted-in standalone bridged call must satisfy requirements (item facet claimed per call): %v", err)
	}
	if err := checkRequirements("my-or", call, testSpec()); err == nil {
		t.Fatal("opt-out standalone plaintext call must keep failing requirements")
	}
}

func TestPlaintextBridgeDeclaration_ToolResultReasoningWithheld(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	be := NewBackend(spec)
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	call.Items = append(call.Items, aipapi.Item{
		Kind:   aipapi.ItemKindToolResult,
		ID:     "tr-1",
		Status: aipapi.ItemStatusCompleted,
		ToolResult: &aipapi.ToolResultItem{
			CallID: "call-1",
			Parts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "tool-hidden plan",
				}},
				{Kind: aipapi.ContentPartText, Text: "output"},
			},
		},
	})
	if be.ResolveReplaySupport != nil {
		got := be.ResolveReplaySupport(context.Background(), call, routing.AttemptCandidate{})
		if len(got.Dialects) != 0 {
			t.Fatalf("tool-result reasoning must withhold every plaintext claim, got %v", got.Dialects)
		}
	}
	if err := checkRequirements("my-or", call, spec); err == nil {
		t.Fatal("tool-result reasoning must fail requirements explicitly, not claim into the encoder")
	}
	_, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if !errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("encode must fail explicit Unrepresentable, got %v", err)
	}
}

func TestDecodeConfig_AllowIDLessBridgeWithoutReasoningReplayRejected(t *testing.T) {
	t.Parallel()
	if err := decodeConfigErr(t, "or-inst", minimalYAML+"allow_idless_reasoning_bridge: true\n"); err == nil {
		t.Fatal("allow_idless_reasoning_bridge without reasoning_replay (default capabilities) must be rejected, not silently inert")
	}
	caps := "capabilities: [streaming, tools]\n"
	if err := decodeConfigErr(t, "or-inst", minimalYAML+caps+"allow_idless_reasoning_bridge: true\n"); err == nil {
		t.Fatal("allow_idless_reasoning_bridge with explicit capabilities lacking reasoning_replay must be rejected")
	}
}

// Bridging drops capsule carriers (here the Anthropic signature) on the
// floor: the degradation must be observable in the log, counts only.
func TestPlaintextBridgeEncoder_LogsLossyBridging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	spec := plaintextBridgeSpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      "deep thought",
		Signature: "sig-secret-3402",
	})
	if _, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err != nil {
		t.Fatalf("opted-in bridged call must encode: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "openresponses_plaintext_reasoning_bridged") {
		t.Fatalf("lossy bridging must be logged, got log %q", out)
	}
	if !strings.Contains(out, "dropped_capsule_parts=1") {
		t.Fatalf("log must count dropped capsule parts, got log %q", out)
	}
	if strings.Contains(out, "sig-secret-3402") || strings.Contains(out, "deep thought") {
		t.Fatalf("log must carry counts only, never reasoning content: %q", out)
	}
}

// Regression (#3415 review F1): a non-opted-in instance must keep encoding
// exact ID-less empty-summary reasoning items exactly as before the bridge.
func TestPlaintextBridgeEncoder_NonOptedInExactIDLessItemPasses(t *testing.T) {
	t.Parallel()
	for name, spec := range map[string]BackendSpec{
		"opt-out":         testSpec(),
		"capability-only": plaintextBridgeCapabilityOnlySpec3402(),
		"opted-in":        plaintextBridgeSpec3402(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				Items: []aipapi.Item{
					{Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Summary: jsoncodec.RawMessage(`[]`), SummaryPresent: true}}},
					{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
				},
			}
			if _, err := buildCreateRequest("my-or", spec, call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err != nil {
				t.Fatalf("exact ID-less empty-summary item must pass for %s: %v", name, err)
			}
		})
	}
}

// Regression (#3415 review F6): resolvers are installed only on opted-in
// instances; everyone else keeps the static declarations with nil seams.
func TestPlaintextBridgeDeclaration_ResolversNilWhenNotOptedIn(t *testing.T) {
	t.Parallel()
	for name, spec := range map[string]BackendSpec{
		"opt-out":         testSpec(),
		"capability-only": plaintextBridgeCapabilityOnlySpec3402(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			be := NewBackend(spec)
			if be.ResolveReplaySupport != nil || be.ResolveDialectSupport != nil {
				t.Fatalf("%s instance must not install bridge resolvers", name)
			}
		})
	}
	be := NewBackend(plaintextBridgeSpec3402())
	if be.ResolveReplaySupport == nil || be.ResolveDialectSupport == nil {
		t.Fatal("opted-in instance must install bridge resolvers")
	}
}

// Characterization (#3415 review F2, legacy variant judged false positive):
// core admission passes the canonical call (Items + Instructions) to the
// resolvers before Open projects anything, and DeriveProtocolRequirements
// reads that same call, so no projection-only reasoning is invisible to the
// predicate. The pinned profile cannot carry instructions reasoning parts
// at all (validateInstructionsRepresentable), so admission withholds and
// the encoder fails closed for them instead of claiming into a rejection.
func TestPlaintextBridgeDeclaration_EffectiveSupportInstructions(t *testing.T) {
	t.Parallel()
	be := NewBackend(plaintextBridgeSpec3402())
	mkCall := func(rp *aipapi.ReasoningPart) aipapi.Call {
		return aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: rp}}}},
			Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		}
	}
	good := mkCall(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "deep thought", Signature: "sig"})
	replay, _ := execbackend.EffectiveReplayDialectSupport(context.Background(), be, good, routing.AttemptCandidate{})
	if len(replay.Dialects) != 0 {
		t.Fatalf("instructions reasoning must withhold every claim, got %v", replay.Dialects)
	}
	bad := mkCall(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "  ", Signature: "sig"})
	replay, _ = execbackend.EffectiveReplayDialectSupport(context.Background(), be, bad, routing.AttemptCandidate{})
	if len(replay.Dialects) != 0 {
		t.Fatalf("unbridgeable instructions reasoning must withhold every claim, got %v", replay.Dialects)
	}
	// End to end: instructions reasoning fails closed at the encoder gate.
	if _, err := buildCreateRequest("my-or", plaintextBridgeSpec3402(), good, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err == nil {
		t.Fatal("instructions reasoning must fail closed at encode")
	}
}

// Characterization: the compaction admission gate shares the spec-aware
// predicate, so an opted-in compaction call with plaintext reasoning passes
// requirements and an opt-out one fails.
func TestPlaintextBridgeDeclaration_CompactionCheckRequirements(t *testing.T) {
	t.Parallel()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"})
	call.Invocation.Operation = aipapi.OperationContextCompaction
	if err := checkRequirements("my-or", call, plaintextBridgeSpec3402()); err != nil {
		t.Fatalf("opted-in compaction call must pass requirements: %v", err)
	}
	if err := checkRequirements("my-or", call, testSpec()); err == nil {
		t.Fatal("opt-out compaction call must fail requirements")
	}
}

type bridgeLogCapture3402 struct{ ctx context.Context }

func (h *bridgeLogCapture3402) Enabled(context.Context, slog.Level) bool { return true }
func (h *bridgeLogCapture3402) Handle(ctx context.Context, _ slog.Record) error {
	h.ctx = ctx
	return nil
}
func (h *bridgeLogCapture3402) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *bridgeLogCapture3402) WithGroup(string) slog.Handler      { return h }

type bridgeCtxKey3402 struct{}

// Regression (#3415 review F5): the lossy-bridging log must carry the request
// context so it correlates with the request/trace.
func TestPlaintextBridgeEncoder_LogUsesRequestContext(t *testing.T) {
	capture := &bridgeLogCapture3402{}
	prev := slog.Default()
	slog.SetDefault(slog.New(capture))
	defer slog.SetDefault(prev)

	spec := plaintextBridgeSpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "deep thought", Signature: "sig"})
	reqCtx := context.WithValue(context.Background(), bridgeCtxKey3402{}, "req-1")
	body, err := prepareCreateRequest(reqCtx, "my-or", spec, call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}, false, streamjson.Fragments{})
	if err != nil {
		t.Fatalf("prepareCreateRequest: %v", err)
	}
	body.Close()
	if capture.ctx == nil || capture.ctx.Value(bridgeCtxKey3402{}) != "req-1" {
		t.Fatalf("bridging log must use request context, got %v", capture.ctx)
	}
}

// Regression (batch F1): an exact-dialect tool-result reasoning part
// is rejected by the representability gate regardless of dialect, so
// it must withhold the plaintext claim at admission instead of
// claiming into the encoder failure.
func TestPlaintextBridgeDeclaration_ToolResultExactReasoningWithheld(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	spec.DialectSupport = aipapi.NormalizeDialectSupport(aipapi.DialectSupport{
		ItemDialects: []aipapi.DialectRequirement{
			{Kind: "item", Dialect: "openresponses.2026-04-24"},
			{Kind: "item", Dialect: "openresponses.reasoning.v1"},
		},
		ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: "openresponses.reasoning.v1"}},
	})
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"})
	call.Items = append(call.Items, aipapi.Item{
		Kind: aipapi.ItemKindToolResult, ID: "tr-1", Status: aipapi.ItemStatusCompleted,
		ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_1", Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true}},
			{Kind: aipapi.ContentPartText, Text: "output"},
		}},
	})
	be := NewBackend(spec)
	if be.ResolveReplaySupport != nil {
		got := be.ResolveReplaySupport(context.Background(), call, routing.AttemptCandidate{})
		if len(got.Dialects) != 0 {
			t.Fatalf("exact tool-result reasoning must withhold every plaintext claim, got %v", got.Dialects)
		}
	}
	if err := checkRequirements("my-or", call, spec); !errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("exact tool-result reasoning must fail requirements, got %v", err)
	}
	if _, err := buildCreateRequest("my-or", spec, call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); !errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("encode must fail explicit Unrepresentable, got %v", err)
	}
}

// Regression (batch F2): a static plaintext dialect declaration must
// not override the per-call bridge predicate on an opted-in instance.
// The decoder accepts any dialect string, so YAML can declare the
// chat dialect statically; when the call is unbridgeable the static
// declaration must be narrowed away, not admitted into the encoder.
func TestPlaintextBridgeDeclaration_StaticDialectDoesNotOverridePredicate(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	spec.DialectSupport = aipapi.NormalizeDialectSupport(aipapi.DialectSupport{
		ItemDialects:      []aipapi.DialectRequirement{{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenAIChatTextV1)}},
		ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIChatTextV1)}},
	})
	bad := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "   "})
	if err := checkRequirements("my-or", bad, spec); !errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("statically declared but unbridgeable plaintext must fail requirements, got %v", err)
	}
	be := NewBackend(spec)
	ds := be.ResolveDialectSupport(context.Background(), bad, routing.AttemptCandidate{})
	for _, dr := range ds.ItemDialects {
		if dr.Dialect == string(aipapi.ReasoningDialectOpenAIChatTextV1) {
			t.Fatalf("static chat item dialect must be narrowed away for an unbridgeable call, got %+v", ds.ItemDialects)
		}
	}
	for _, dr := range ds.ReasoningDialects {
		if dr.Dialect == string(aipapi.ReasoningDialectOpenAIChatTextV1) {
			t.Fatalf("static chat reasoning dialect must be narrowed away for an unbridgeable call, got %+v", ds.ReasoningDialects)
		}
	}
	// Positive control: the same static declaration with bridgeable
	// plaintext still satisfies requirements through the bridge claim.
	good := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"})
	if err := checkRequirements("my-or", good, spec); err != nil {
		t.Fatalf("bridgeable plaintext under a static declaration must pass requirements: %v", err)
	}
}

// assertIDLessReasoningItem3402 checks the wire carries an ID-less
// reasoning item whose single summary_text segment is wantText.
func assertIDLessReasoningItem3402(t *testing.T, body []byte, wantText string) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		t.Fatal(err)
	}
	var found map[string]json.RawMessage
	for _, item := range input {
		if string(item["type"]) == `"reasoning"` {
			found = item
		}
	}
	if found == nil {
		t.Fatalf("no reasoning input item in %s", body)
	}
	if _, present := found["id"]; present {
		t.Fatalf("bridged item must have no id key at all, got %s", found["id"])
	}
	var summary []map[string]any
	if err := json.Unmarshal(found["summary"], &summary); err != nil {
		t.Fatalf("summary missing/invalid: %v", err)
	}
	if len(summary) != 1 || summary[0]["type"] != "summary_text" || summary[0]["text"] != wantText {
		t.Fatalf("summary = %v, want one summary_text %q", summary, wantText)
	}
}

// End-to-end through Backend.Open with a factory-built opted-in
// instance: projection, admission and the wire body all agree, and
// the Anthropic signature never leaves the proxy.
func TestPlaintextBridgeOpen_EndToEndWire(t *testing.T) {
	t.Parallel()
	capsYAML := "capabilities: [streaming, tools, vision, documents, reasoning, parallel_tool_calls, ordered_items, assistant_phase, item_references, compaction, opaque_extensions, reasoning_replay]\nallow_idless_reasoning_bridge: true\n"
	be, obs := newObserverBackend(t, capsYAML, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completeResourceJSON)
	})
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "deep thought", Signature: "sig-secret-3402"})
	es, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = drainManagedEvents(t, es)
	if obs.count() != 1 {
		t.Fatalf("observer request count = %d, want exactly 1", obs.count())
	}
	req := obs.last(t)
	if strings.Contains(string(req.Body), "sig-secret-3402") {
		t.Fatalf("anthropic signature bytes must never reach the wire: %s", req.Body)
	}
	assertIDLessReasoningItem3402(t, req.Body, "deep thought")
}

// The compaction operation shares the create skeleton: the bridged
// reasoning must reach the compact endpoint wire, not only pass the
// requirements gate.
func TestPlaintextBridgeCompaction_EndToEndWire(t *testing.T) {
	t.Parallel()
	capsYAML := "capabilities: [streaming, tools, vision, documents, reasoning, parallel_tool_calls, ordered_items, assistant_phase, item_references, compaction, opaque_extensions, reasoning_replay]\nallow_idless_reasoning_bridge: true\n"
	be, obs := newObserverBackend(t, capsYAML, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completeCompactResourceJSON)
	})
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix"})
	call.Invocation.Operation = aipapi.OperationContextCompaction
	es, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = drainManagedEvents(t, es)
	if obs.count() != 1 {
		t.Fatalf("observer request count = %d, want exactly 1", obs.count())
	}
	req := obs.last(t)
	if req.Path != "/responses/compact" {
		t.Fatalf("path = %q, want /responses/compact", req.Path)
	}
	assertIDLessReasoningItem3402(t, req.Body, "plan the fix")
}

func TestPlaintextBridgeEncoder_UnbridgeableFailsClosedWhenOptedIn(t *testing.T) {
	t.Parallel()
	spec := plaintextBridgeSpec3402()
	call := plaintextBridgeCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "   ",
	})
	if _, err := buildCreateRequest("my-or", spec, call,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}); err == nil {
		t.Fatal("whitespace-only plaintext must fail closed even when opted in")
	}
}
