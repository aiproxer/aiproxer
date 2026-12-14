package contract

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestFeatureOwnerAssignmentsCoverRequiredBoundaries(t *testing.T) {
	for _, boundary := range []string{"frontend", "core", "backend", "connector", "sentinel"} {
		found := false
		for _, owner := range ReleaseCriticalFeatureOwners() {
			if boundary == "frontend" && len(owner.Frontend) > 0 && len(owner.ExecutableTests) > 0 ||
				boundary == "core" && len(owner.Core) > 0 && len(owner.ExecutableTests) > 0 ||
				boundary == "backend" && len(owner.Backend) > 0 && len(owner.ExecutableTests) > 0 ||
				boundary == "connector" && owner.Feature == "connector_host" && len(owner.ExecutableTests) > 0 ||
				boundary == "sentinel" && len(owner.Sentinel) > 0 && len(owner.ExecutableTests) > 0 {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("boundary %q has no executable owner", boundary)
		}
	}
}

func TestConnectorFieldLossMutation_DetectedAndRejectedInInvocationMapping(t *testing.T) {
	t.Parallel()
	text := "hello"
	inv := backendplugin.Invocation{
		RequestID: "req-1", AttemptID: "att-1", ALegID: "aleg-1", BLegID: "bleg-1", CanonicalModelID: "model-1",
		ProxyOwnedSessionID: "session-auth-123",
		SemanticExtensions: []backendplugin.SemanticExtension{
			{Namespace: "aip", Type: "prompt_cache_key", Implementor: "proxy", Direction: "request", Presence: backendplugin.SemanticExtensionValue, Data: backendplugin.RawJSONFromBytes([]byte(`"cache-1"`))},
		},
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "m1", Status: "completed", Role: backendplugin.RoleUser,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
	call, err := backendplugin.CallFromInvocation(inv)
	if err != nil {
		t.Fatalf("unmutated invocation failed: %v", err)
	}
	if call.Session.AuthoritativeSessionID != "session-auth-123" {
		t.Fatalf("expected authoritative session ID, got %q", call.Session.AuthoritativeSessionID)
	}
	if value, err := call.PromptCacheKeyValue(); err != nil || value != "cache-1" {
		t.Fatalf("unmutated invocation cache key = %q, err = %v", value, err)
	}

	invalidInv := inv
	invalidInv.RequestID = ""
	if _, err := backendplugin.CallFromInvocation(invalidInv); err == nil {
		t.Fatalf("connector field loss mutation of required RequestID was not rejected")
	}

	fieldLossInv := inv
	fieldLossInv.ProxyOwnedSessionID = ""
	mutatedCall, err := backendplugin.CallFromInvocation(fieldLossInv)
	if err != nil {
		t.Fatalf("mutated invocation conversion failed: %v", err)
	}
	if mutatedCall.Session.AuthoritativeSessionID == call.Session.AuthoritativeSessionID {
		t.Fatalf("connector field loss mutation was not detected: session authority remained intact")
	}

	carrierLossInv := inv
	carrierLossInv.SemanticExtensions = nil
	carrierLossCall, err := backendplugin.CallFromInvocation(carrierLossInv)
	if err != nil {
		t.Fatalf("carrier loss invocation conversion failed: %v", err)
	}
	if value, err := carrierLossCall.PromptCacheKeyValue(); err != nil || value != "" {
		t.Fatalf("invocation without carrier produced cache key %q, err = %v", value, err)
	}
}
