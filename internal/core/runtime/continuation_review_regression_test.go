package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestRecvTurnFactsTrackContinuationForSupportedOperationWithoutObserver(t *testing.T) {
	call := aipapi.Call{Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenResponsesCreate}}
	facts := newRecvTurnFacts(context.Background(), recvTurnFactsInput{baseline: call})
	if !facts.trackContinuation {
		t.Fatal("supported continuation operation must track continuation surface without an observer")
	}
}

func TestReleasedContinuationEventTracksSurfaceWithoutObserver(t *testing.T) {
	attempt := &attemptSession{cand: routing.AttemptCandidate{
		Key:     "provider-a:m",
		Primary: routing.Primary{Backend: "provider-a", Model: "m"},
	}}
	pipeline := &responsePipeline{}
	pipeline.observeReleasedContinuationEvent(attempt, aipapi.Event{
		Kind: aipapi.EventReasoningDelta, Delta: "think",
	})
	surface := attempt.continuationSurfaceSnapshot()
	if !surface.ProviderBound {
		t.Fatalf("surface = %+v, want provider-bound after released reasoning output", surface)
	}
	if surface.BackendID != "provider-a" || surface.CandidateKey != "provider-a:m" || surface.Model != "m" {
		t.Fatalf("surface identity = %+v, want provider-a:m", surface)
	}
	if len(surface.NativeRequirements) != 1 || surface.NativeRequirements[0].Kind != "reasoning" {
		t.Fatalf("native requirements = %+v, want reasoning evidence", surface.NativeRequirements)
	}
}

func TestContinuationObserverOfSuppressesHiddenThinker(t *testing.T) {
	calls := 0
	observer := func(routing.ContinuationSurface) { calls++ }
	suppressed := &responsePipeline{continuationObserver: observer, continuationSuppressed: true}
	if continuationObserverOf(suppressed) != nil {
		t.Fatal("suppressed pipeline still exposed its continuation observer")
	}
	notifyAttemptContinuationSurface(continuationObserverOf(suppressed), &attemptSession{}, true)
	if calls != 0 {
		t.Fatalf("suppressed observer calls = %d, want 0", calls)
	}
	visible := &responsePipeline{continuationObserver: observer}
	notifyAttemptContinuationSurface(continuationObserverOf(visible), &attemptSession{}, true)
	if calls != 1 {
		t.Fatalf("visible observer calls = %d, want 1", calls)
	}
}
