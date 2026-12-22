package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controltool"
)

func TestContinuationNativeRequirementsCoalesceDialectSupport(t *testing.T) {
	reqs := aipapi.ProtocolRequirements{Capabilities: []aipapi.Capability{aipapi.CapabilityReasoning}}
	got := continuationNativeRequirements(
		reqs, "provider-a", "m",
		aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenResponsesItemV1}},
		aipapi.DialectSupport{ReasoningDialects: []aipapi.DialectRequirement{{
			Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenResponsesItemV1), Implementor: "impl",
		}}},
	)
	if len(got) != 1 {
		t.Fatalf("native requirements = %+v, want one coalesced reasoning requirement", got)
	}
	if got[0].Dialect != string(aipapi.ReasoningDialectOpenResponsesItemV1) || got[0].Implementor != "impl" {
		t.Fatalf("native requirement = %+v, want dialect with implementor impl", got[0])
	}
}

func TestSwallowedControlCallDoesNotStampContinuationSurface(t *testing.T) {
	provider := &interceptProvider{}
	rig := newInterceptRig(t, provider, interceptActivation(t, provider, controltool.DefaultMaxArgsBytes))
	var surfaces []routing.ContinuationSurface
	rig.p.continuationObserver = func(surface routing.ContinuationSurface) {
		surfaces = append(surfaces, surface)
	}
	ev := interceptStart("control-1", interceptToolName)
	ev.ProviderToolItemID = "provider-tool-1"
	released, err := rig.drive(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(released) != 0 {
		t.Fatalf("released = %+v, want control call swallowed", released)
	}
	if len(surfaces) != 0 {
		t.Fatalf("observed surfaces = %+v, want none for swallowed control call", surfaces)
	}
	if snap := rig.attempt.continuationSurfaceSnapshot(); snap.ProviderBound || len(snap.NativeRequirements) != 0 {
		t.Fatalf("attempt surface = %+v, want portable after swallowed control call", snap)
	}
}

func TestHiddenInterleavedThinkerSuppressesContinuationSurface(t *testing.T) {
	pipeline := &responsePipeline{continuationObserver: func(routing.ContinuationSurface) {}}
	thinker := &retryRecvStream{responsePipeline: pipeline}
	newHiddenInterleavedStream(thinker, nil, interleavedstate.State{})
	if !pipeline.continuationSuppressed {
		t.Fatal("hidden thinker continuation surface was not suppressed")
	}
	newVisibleInterleavedStream(thinker, nil, interleavedstate.State{})
	if pipeline.continuationSuppressed {
		t.Fatal("visible thinker continuation surface remained suppressed")
	}
}

// TestObserveContinuationEventArgsDeltaProviderItemID proves a provider tool
// item ID carried only by a tool-call arguments delta stamps provider-bound
// evidence, matching what the continuation recorder persists for the same
// event.
func TestObserveContinuationEventArgsDeltaProviderItemID(t *testing.T) {
	attempt := &attemptSession{cand: routing.AttemptCandidate{
		Key:     "provider-a:m",
		Primary: routing.Primary{Backend: "provider-a", Model: "m"},
	}}
	surface, changed := attempt.observeContinuationEvent(aipapi.Event{
		Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: "{",
		ProviderToolItemID: "ctc_1",
	})
	if !changed || !surface.ProviderBound {
		t.Fatalf("surface = %+v changed=%v, want provider-bound from args-delta provider item ID", surface, changed)
	}
	found := false
	for _, req := range surface.NativeRequirements {
		if req.Kind == "provider_tool_item" && req.BackendID == "provider-a" && req.Model == "m" {
			found = true
		}
	}
	if !found {
		t.Fatalf("native requirements = %+v, want provider_tool_item for provider-a/m", surface.NativeRequirements)
	}
}

// TestObserveContinuationEventItemMessageReasoningPart proves native
// reasoning embedded in a message item's content stamps provider-bound
// evidence with its explicit dialect, matching the recorder's whole-item
// persistence.
func TestObserveContinuationEventItemMessageReasoningPart(t *testing.T) {
	attempt := &attemptSession{cand: routing.AttemptCandidate{
		Key:     "provider-a:m",
		Primary: routing.Primary{Backend: "provider-a", Model: "m"},
	}}
	surface, changed := attempt.observeContinuationEvent(aipapi.Event{
		Kind: aipapi.EventItem,
		Item: &aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{
				Kind: aipapi.ContentPartReasoning,
				Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think", Signature: "sig",
				},
			}},
		},
	})
	if !changed || !surface.ProviderBound {
		t.Fatalf("surface = %+v changed=%v, want provider-bound from message reasoning part", surface, changed)
	}
	foundReq, foundDialect := false, false
	for _, req := range surface.NativeRequirements {
		if req.Kind == "reasoning" && req.Dialect == string(aipapi.ReasoningDialectAnthropicThinkingV1) {
			foundReq = true
		}
	}
	for _, d := range surface.ReasoningDialects {
		if d == aipapi.ReasoningDialectAnthropicThinkingV1 {
			foundDialect = true
		}
	}
	if !foundReq || !foundDialect {
		t.Fatalf("surface = %+v, want reasoning native requirement and dialect %q", surface, aipapi.ReasoningDialectAnthropicThinkingV1)
	}
}

// TestObserveContinuationEventRecordsExplicitReasoningDialect proves an
// explicit reasoning-part dialect observed on released output joins the
// surface's replay dialects, so frontends do not need a separate support
// declaration to preserve the exact recorded part.
func TestObserveContinuationEventRecordsExplicitReasoningDialect(t *testing.T) {
	attempt := &attemptSession{cand: routing.AttemptCandidate{
		Key:     "provider-a:m",
		Primary: routing.Primary{Backend: "provider-a", Model: "m"},
	}}
	surface, changed := attempt.observeContinuationEvent(aipapi.Event{
		Kind: aipapi.EventReasoningPart,
		Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think", Signature: "sig",
		},
	})
	if !changed || !surface.ProviderBound {
		t.Fatalf("surface = %+v changed=%v, want provider-bound from explicit reasoning part", surface, changed)
	}
	for _, d := range surface.ReasoningDialects {
		if d == aipapi.ReasoningDialectAnthropicThinkingV1 {
			return
		}
	}
	t.Fatalf("reasoning dialects = %+v, want observed %q", surface.ReasoningDialects, aipapi.ReasoningDialectAnthropicThinkingV1)
}
