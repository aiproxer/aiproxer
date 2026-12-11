package runtime

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func cacheControlAdmissionCall(t *testing.T) aipapi.Call {
	t.Helper()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
	if err != nil {
		t.Fatal(err)
	}
	return aipapi.Call{
		Items:              []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
}

func TestEvaluateCandidateAdmission_automaticCachePolicyBoundary(t *testing.T) {
	t.Parallel()
	call := cacheControlAdmissionCall(t)
	ex := TestExecutor()
	cand := routing.AttemptCandidate{Key: "legacy:g", Primary: routing.Primary{Backend: "legacy"}}
	be := execbackend.Backend{Caps: aipapi.NewBackendCaps()}
	req := capabilities.NewFailoverRequirementSet(call)

	strict := ex.evaluateCandidateAdmission(capabilities.WithStrictCacheControl(t.Context()), "trace-1", call, cand, be, req, false)
	if strict.admitRes.Kind != aipapi.NegotiationReject {
		t.Fatalf("strict kind=%s err=%v", strict.admitRes.Kind, strict.admitRes.Err())
	}
	serve := ex.evaluateCandidateAdmission(t.Context(), "trace-1", call, cand, be, req, false)
	if serve.admitRes.Kind != aipapi.NegotiationDowngrade ||
		!hasAutomaticCacheDowngrade(serve.admitRes.Capability) {
		t.Fatalf("serve kind=%s downgraded=%v err=%v", serve.admitRes.Kind, serve.admitRes.Capability.Downgraded, serve.admitRes.Err())
	}
	if !serve.automaticCacheReported {
		t.Fatal("serve downgrade was not marked for diagnostics")
	}
	if len(call.SemanticExtensions) != 1 || call.SemanticExtensions[0].Data == nil {
		t.Fatalf("baseline carrier mutated: %+v", call.SemanticExtensions)
	}
}

func TestRestoreAutomaticCacheControlFromBaseline_ReassertsOriginalClientValue(t *testing.T) {
	t.Parallel()
	baseline := cacheControlAdmissionCall(t)
	attempt := aipapi.CloneCall(baseline)
	mutated, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	attempt.SemanticExtensions[0] = mutated
	other := aipapi.SemanticExtension{
		Namespace: "acme", Type: "widget", Implementor: "vendor",
		Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
		Data: json.RawMessage(`"x"`),
	}
	attempt.SemanticExtensions = append(attempt.SemanticExtensions, other)

	restoreAutomaticCacheControlFromBaseline(baseline, &attempt)
	ttl, ok, err := attempt.AutomaticCacheControl()
	if err != nil || !ok || ttl != aipapi.AutomaticCacheTTLDefault {
		t.Fatalf("ttl=%q ok=%v err=%v", ttl, ok, err)
	}
	if len(attempt.SemanticExtensions) != 2 || attempt.SemanticExtensions[1].Type != "widget" {
		t.Fatalf("extensions=%+v", attempt.SemanticExtensions)
	}
}

func TestRestoreAutomaticCacheControlFromBaseline_RemovesHookAddedDirective(t *testing.T) {
	t.Parallel()
	baseline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	attempt := aipapi.CloneCall(baseline)
	attempt.SemanticExtensions = []aipapi.SemanticExtension{ext}
	restoreAutomaticCacheControlFromBaseline(baseline, &attempt)
	if _, ok, err := attempt.AutomaticCacheControl(); err != nil || ok {
		t.Fatalf("hook-added directive survived: ok=%v err=%v", ok, err)
	}
}

func TestHasAutomaticCacheDowngrade_IsClassSpecific(t *testing.T) {
	t.Parallel()
	if !hasAutomaticCacheDowngrade(aipapi.NegotiationResult{
		Kind: aipapi.NegotiationDowngrade,
		Downgraded: []aipapi.Capability{
			aipapi.CapabilityReasoning,
			aipapi.CapabilityAutomaticCacheControl,
		},
	}) {
		t.Fatal("mixed downgrade did not report cache loss")
	}
	other := aipapi.NegotiationResult{Kind: aipapi.NegotiationDowngrade, Downgraded: []aipapi.Capability{aipapi.CapabilityReasoning}}
	if hasAutomaticCacheDowngrade(other) || slices.Contains(other.Downgraded, aipapi.CapabilityAutomaticCacheControl) {
		t.Fatalf("unrelated downgrade reported cache loss: %+v", other)
	}
}
