package runtime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestExecutorProviderBoundContinuationPinsCandidateBeforeOpen(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opens := map[string]int{"a": 0, "b": 0}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	// One attempt slot proves the pre-open pin rejection of a:m is not charged
	// to the route attempt budget before b:m opens.
	ex.MaxAttempts = 1
	ex.Backends = affinityTestBackends(opens, nil, "a", "b")
	call := affinityTestCall("a:m|b:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "b", Model: "m", CandidateKey: "b:m"},
	})
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	if opens["a"] != 0 || opens["b"] != 1 {
		t.Fatalf("provider-bound continuation opened wrong candidate: %+v", opens)
	}
}

func TestExecutorPortableContinuationReroutesToFirstEligibleCandidate(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opens := map[string]int{"a": 0, "b": 0}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = affinityTestBackends(opens, nil, "a", "b")
	call := affinityTestCall("a:m|b:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProfileID: "openresponses", Model: "m"},
	})
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	if opens["a"] != 1 || opens["b"] != 0 {
		t.Fatalf("portable continuation did not reroute: %+v", opens)
	}
}

// TestExecutorContinuationConstraintDoesNotFreezeStoredRequirements proves the
// executor does not turn a constraint's stored protocol requirements into a
// frozen admission baseline: requirements are re-derived from the materialized
// call, so an old turn's call-level capability cannot reject a current candidate.
func TestExecutorContinuationConstraintDoesNotFreezeStoredRequirements(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opens := map[string]int{"a": 0}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = affinityTestBackends(opens, nil, "a")
	call := affinityTestCall("a:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Requirements: aipapi.ProtocolRequirements{Capabilities: []aipapi.Capability{aipapi.CapabilityTools}},
	})
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	if opens["a"] != 1 {
		t.Fatalf("opens=%+v want a=1", opens)
	}
}

// TestPinnedContinuationProviderFailureIsNotClassifiedAsPinRejection proves
// that when the pinned candidate is attempted and fails before output, the
// fallback candidates' pin rejections do not replace that upstream failure
// with a previous_response_not_found classification.
func TestPinnedContinuationProviderFailureIsNotClassifiedAsPinRejection(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var opensB atomic.Int32
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return nil, aipapi.RecoverablePreOutputError(errors.New("provider-a temporarily unavailable"))
			},
		},
		"provider-b": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opensB.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "answer"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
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
		t.Fatal("expected route exhaustion error after pinned provider failure")
	}
	if routing.IsContinuationRejection(err) {
		t.Fatalf("pinned provider failure was masked as a continuation rejection: %v", err)
	}
	if opensB.Load() != 0 {
		t.Fatalf("provider-b opens = %d, want 0", opensB.Load())
	}
}

// TestPinnedContinuationParallelGroupRejectsBeforeOpen proves a parallel
// route whose candidates all fail the stored pin is classified as a
// continuation rejection (previous_response_not_found at the wire), with
// zero backend opens, exactly like the sequential route.
func TestPinnedContinuationParallelGroupRejectsBeforeOpen(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	opens := map[string]int{}
	ex.Backends = affinityTestBackends(opens, nil, "provider-b", "provider-c")
	call := affinityTestCall("provider-b:m!provider-c:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "provider-a", Model: "m", CandidateKey: "provider-a:m"},
	})
	stream, err := ex.Execute(ctx, call)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil || !routing.IsContinuationRejection(err) {
		t.Fatalf("Execute err = %v, want continuation pin rejection", err)
	}
	if opens["provider-b"] != 0 || opens["provider-c"] != 0 {
		t.Fatalf("parallel pinned rejection opened backends: %+v", opens)
	}
}

// TestPinnedContinuationParallelMatchingFailureIsNotPinRejection proves
// that when the matching parallel candidate is attempted and fails, the
// pin-rejected sibling does not mask that failure as a missing parent.
func TestPinnedContinuationParallelMatchingFailureIsNotPinRejection(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	opens := map[string]int{}
	ex.Backends = affinityTestBackends(opens, map[string]error{
		"provider-a": aipapi.RecoverablePreOutputError(errors.New("provider-a temporarily unavailable")),
	}, "provider-a", "provider-b")
	call := affinityTestCall("provider-a:m!provider-b:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "provider-a", Model: "m", CandidateKey: "provider-a:m"},
	})
	stream, err := ex.Execute(ctx, call)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil {
		t.Fatal("expected route failure after matching parallel candidate failed")
	}
	if routing.IsContinuationRejection(err) {
		t.Fatalf("matching provider failure was masked as a continuation rejection: %v", err)
	}
}
