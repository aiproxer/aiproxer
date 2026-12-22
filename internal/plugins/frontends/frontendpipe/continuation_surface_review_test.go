package frontendpipe_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestContinuationSurfaceTrackerUsesLatestNonEmptyReasoningDialects(t *testing.T) {
	tracker := &frontendpipe.ContinuationSurfaceTracker{}
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		BackendID: "thinker", CandidateKey: "thinker:m", Model: "m",
		ReasoningDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1},
	})
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		BackendID: "executor", CandidateKey: "executor:m", Model: "m",
		ReasoningDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1},
	})
	got, ok := tracker.Snapshot()
	if !ok {
		t.Fatal("tracker has no surface")
	}
	if len(got.ReasoningDialects) != 1 || got.ReasoningDialects[0] != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("reasoning dialects = %+v, want latest executor dialects only", got.ReasoningDialects)
	}
}

func TestContinuationSurfaceTrackerKeepsPriorReasoningDialectsWhenLatestEmpty(t *testing.T) {
	tracker := &frontendpipe.ContinuationSurfaceTracker{}
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		BackendID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
		ReasoningDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1},
	})
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		BackendID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
	})
	got, ok := tracker.Snapshot()
	if !ok {
		t.Fatal("tracker has no surface")
	}
	if len(got.ReasoningDialects) != 1 || got.ReasoningDialects[0] != aipapi.ReasoningDialectAnthropicThinkingV1 {
		t.Fatalf("reasoning dialects = %+v, want prior dialects preserved", got.ReasoningDialects)
	}
}
