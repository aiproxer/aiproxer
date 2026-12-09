package compactioncontinuity

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveOwnership_RealCompactionProducerAndAcceptedRunner(t *testing.T) {
	for _, items := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "items"}[items], func(t *testing.T) {
			for _, failed := range []bool{false, true} {
				p, parent, background := openFixture(t)
				if failed {
					parent.injectionErr = errors.New("fixture pending-state failure")
				}
				call := openCall()
				if items {
					projected, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
					if err != nil {
						t.Fatal(err)
					}
					call.Messages = nil
					call.Items = projected
				}
				state := conversationprojection.NewDirectiveState(call, true)
				ctx := conversationprojection.WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
				preview := compaction.RequestPreview{Kind: compaction.PreviewCompletionCandidate, BoundaryFingerprint: "directive-compaction-boundary"}
				run := func() {
					t.Helper()
					if err := extensions.RunCompactionPreserverBeforeRequest(ctx, nil, nil, []compaction.Preserver{p}, &call, preview, openMeta(), compaction.Services{BackgroundAux: background}); err != nil {
						t.Fatal(err)
					}
				}
				run()
				facts := state.Facts(call)
				want := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: 0}
				if items {
					want = policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 2}
				}
				count := 1
				if failed {
					count = 0
				}
				if !facts.Complete || !facts.SourceMappingComplete || len(facts.Owned) != count {
					t.Fatalf("failed=%v facts=%+v", failed, facts)
				}
				if !failed && facts.Owned[0].Position != want {
					t.Fatalf("owned=%+v want %v", facts.Owned, want)
				}
				run()
				again := state.Facts(call)
				if len(again.Owned) != count || !again.Complete || !again.SourceMappingComplete {
					t.Fatalf("no-op fabricated/lost ownership: %+v", again)
				}
				if !failed && again.Owned[0] != facts.Owned[0] {
					t.Fatal("no-op changed occurrence identity")
				}
			}
		})
	}
}
