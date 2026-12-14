package capabilities_test

import (
	"context"
	"encoding/json"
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
		Items:              []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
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
