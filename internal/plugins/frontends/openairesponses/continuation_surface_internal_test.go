package openairesponses

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestCanonicalOutputForNativeReasoningKeepsObservedDialectAfterSurfaceReplacement(t *testing.T) {
	capture := &canonicalContinuationCapture{}
	tracker := &frontendpipe.ContinuationSurfaceTracker{}
	turn := &continuationTurn{
		surface:        tracker,
		canonical:      aipcont.NewStreamRecorder(capture, aipcont.ContinuationRecord{}, func() {}),
		canonicalStore: capture,
	}
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		ReasoningDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1},
	})
	ctx := context.Background()
	turn.observeCanonicalEvent(ctx, aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "think"})
	turn.observeCanonicalEvent(ctx, aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"})
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		ReasoningDialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1},
	})
	turn.observeCanonicalEvent(ctx, aipapi.Event{Kind: aipapi.EventResponseFinished})
	surface, ok := tracker.Snapshot()
	if !ok {
		t.Fatal("tracker has no surface")
	}
	if len(surface.ReasoningDialects) != 1 || surface.ReasoningDialects[0] != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("final surface dialects = %+v, want replaced executor dialect", surface.ReasoningDialects)
	}
	items, found := turn.canonicalOutputForNativeReasoning(surface, true)
	if !found {
		t.Fatal("canonical output was dropped after the surface dialect was replaced")
	}
	var got *aipapi.ReasoningPart
	for _, item := range items {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			got = item.Reasoning.Reasoning
			break
		}
	}
	if got == nil || got.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || got.Text != "think" || got.Signature != "sig" {
		t.Fatalf("canonical reasoning = %+v, want anthropic thinking think/sig", got)
	}
}
