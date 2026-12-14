package openaicompat_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: a Responses-flavor compatible backend serving a reasoning model
// outside the automatic replay catalog (muse-ember-1.1 via a custom
// prefix) declares Responses reasoning replay, so client-sent reasoning
// history reaches the upstream instead of being stripped at admission.
// Source: #2886 — translated bodies never carry reasoning items while
// direct Pi->Meta sessions with the same model do; the Responses encoder
// already emits exact reasoning items (reasoningPartToInputItem).
// Mutant: resolve replay support through the model/prefix catalog gate
// -> empty support and no reasoning_replay cap -> FAIL.
func TestResponsesCompatibleBackend_DeclaresReasoningReplayForNonCatalogModel(t *testing.T) {
	t.Parallel()
	be := backend.NewBackend(backend.BackendSpec{
		ID:                 "meta",
		BaseURL:            "https://example.invalid/v1",
		Flavor:             backend.FlavorResponses,
		CompatibleModeAuth: true,
		HTTPClient:         &http.Client{Timeout: time.Second},
		ResolveFlavor:      func(aipapi.Call) backend.Flavor { return backend.FlavorResponses },
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	call := aipapi.Call{}

	if be.ResolveReplaySupport == nil {
		t.Fatal("backend must resolve replay support")
	}
	got := be.ResolveReplaySupport(context.Background(), call, cand)
	found := false
	for _, d := range got.Dialects {
		if d == aipapi.ReasoningDialectOpenAIResponsesItemV1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("responses-compatible backend must declare responses reasoning replay for muse-ember-1.1, got %v", got.Dialects)
	}

	caps := be.ResolveCaps(context.Background(), call, cand)
	if _, ok := caps[aipapi.CapabilityReasoningReplay]; !ok {
		t.Fatalf("responses-compatible backend must advertise reasoning_replay cap for muse-ember-1.1, caps=%v", caps)
	}
}
