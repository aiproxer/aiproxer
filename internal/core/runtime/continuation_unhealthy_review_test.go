package runtime_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/policy"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// TestPinnedContinuationUnhealthyProviderSkippedIsNotPinRejection proves a
// temporarily unhealthy pinned candidate skipped before planning is not
// reported as a missing parent: the route included a matching candidate and
// the rejection came from the fallback candidate's pin check.
func TestPinnedContinuationUnhealthyProviderSkippedIsNotPinRejection(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.CandidateHealth = policy.StaticUnhealthy{"provider-a:m": {}}
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				t.Fatal("unhealthy pinned provider must not open")
				return nil, nil
			},
		},
		"provider-b": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				t.Fatal("pin-rejected fallback provider must not open")
				return nil, nil
			},
		},
	}
	call := affinityTestCall("provider-a:m|provider-b:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "provider-a", Model: "m", CandidateKey: "provider-a:m"},
	})
	stream, err := ex.Execute(ctx, call)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil {
		t.Fatal("expected route failure after the pinned provider was unhealthy")
	}
	if routing.IsContinuationRejection(err) {
		t.Fatalf("unhealthy pinned candidate was classified as a continuation pin rejection: %v", err)
	}
}
