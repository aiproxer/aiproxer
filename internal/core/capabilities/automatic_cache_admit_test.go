package capabilities_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func automaticCacheCall(t *testing.T) (aipapi.Call, aipapi.SemanticExtension) {
	t.Helper()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	return aipapi.Call{
		Messages:           []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}, ext
}

func automaticCacheFacts(caps aipapi.BackendCaps, support aipapi.DialectSupport) capabilities.CandidateFacts {
	return capabilities.CandidateFacts{
		Caps:           caps,
		DialectSupport: support,
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(
			caps, aipapi.ReasoningReplaySupport{},
		),
	}
}

func TestAdmitCandidate_automaticCacheExactSupportIsLossless(t *testing.T) {
	t.Parallel()
	call, _ := automaticCacheCall(t)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}}
	facts := automaticCacheFacts(caps, support)
	facts.ProjectionTarget.SupportedExtensions = support.ExtensionTypes
	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationLossless {
		t.Fatalf("kind=%s err=%v", res.Kind, res.Err())
	}
}

func TestAdmitCandidate_automaticCacheStrictRejectsUnsupported(t *testing.T) {
	t.Parallel()
	call, _ := automaticCacheCall(t)
	frozen := aipapi.DeriveProtocolRequirements(call)
	facts := automaticCacheFacts(aipapi.NewBackendCaps(), aipapi.DialectSupport{})
	facts.FrozenRequirements = &frozen
	facts.StrictCacheControl = true
	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("kind=%s err=%v", res.Kind, res.Err())
	}
}

func TestAdmitCandidate_automaticCacheServeDowngradesOnlyThatObligation(t *testing.T) {
	t.Parallel()
	call, ext := automaticCacheCall(t)
	other := aipapi.SemanticExtension{
		Namespace: "acme", Type: "widget", Implementor: "vendor",
		Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
		Data: json.RawMessage(`"x"`),
	}
	call.SemanticExtensions = append(call.SemanticExtensions, other)
	frozen := aipapi.DeriveProtocolRequirements(call)
	otherReq := aipapi.ExtensionRequirement{Namespace: "acme", Type: "widget", Implementor: "vendor"}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityOpaqueExtensions)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{otherReq}}
	facts := automaticCacheFacts(caps, support)
	facts.ProjectionTarget.SupportedExtensions = support.ExtensionTypes
	facts.FrozenRequirements = &frozen

	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationDowngrade || !slices.Contains(res.Capability.Downgraded, aipapi.CapabilityAutomaticCacheControl) {
		t.Fatalf("kind=%s downgraded=%v err=%v", res.Kind, res.Capability.Downgraded, res.Err())
	}
	if len(call.SemanticExtensions) != 2 || call.SemanticExtensions[0].Type != ext.Type {
		t.Fatalf("candidate call mutated: %+v", call.SemanticExtensions)
	}
	if !slices.Contains(frozen.Capabilities, aipapi.CapabilityAutomaticCacheControl) ||
		!slices.Contains(frozen.ExtensionTypes, aipapi.AutomaticCacheControlRequirement()) {
		t.Fatalf("frozen requirements mutated: %+v", frozen)
	}
}

func TestAdmitCandidate_automaticCacheComposesWithReasoningDowngrade(t *testing.T) {
	t.Parallel()
	call, _ := automaticCacheCall(t)
	call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
		Kind:      aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Opaque: json.RawMessage(`{"id":"rs_1"}`)},
	}}})
	frozen := aipapi.DeriveProtocolRequirements(call)
	facts := automaticCacheFacts(aipapi.NewBackendCaps(), aipapi.DialectSupport{})
	facts.FrozenRequirements = &frozen
	facts.AttemptPolicy = aipapi.AttemptLogSkip
	res := capabilities.AdmitCandidate(t.Context(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationDowngrade || !slices.Contains(res.Capability.Downgraded, aipapi.CapabilityAutomaticCacheControl) ||
		!slices.Contains(res.Capability.Downgraded, aipapi.CapabilityReasoningReplay) {
		t.Fatalf("expected both downgrades, got %+v", res)
	}
	frozen.ExtensionTypes = append(frozen.ExtensionTypes, aipapi.ExtensionRequirement{Namespace: "acme", Type: "widget", Implementor: "vendor"})
	res = capabilities.AdmitCandidate(t.Context(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationReject || len(res.Requirements.MissingExtensions) != 1 || res.Requirements.MissingExtensions[0].Type != "widget" {
		t.Fatalf("unrelated frozen extension must still reject, got %+v", res)
	}
}

func TestAdmitCandidate_automaticCacheServeStillRejectsResidualFailure(t *testing.T) {
	t.Parallel()
	call, _ := automaticCacheCall(t)
	call.SemanticExtensions = append(call.SemanticExtensions, aipapi.SemanticExtension{
		Namespace: "acme", Type: "widget", Implementor: "vendor",
		Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
		Data: json.RawMessage(`"x"`),
	})
	frozen := aipapi.DeriveProtocolRequirements(call)
	facts := automaticCacheFacts(aipapi.NewBackendCaps(), aipapi.DialectSupport{})
	facts.FrozenRequirements = &frozen
	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("kind=%s err=%v", res.Kind, res.Err())
	}
}
