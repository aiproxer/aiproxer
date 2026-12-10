package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestContinuationTransaction_RefreshesDirectiveEvidence(t *testing.T) {
	for _, coverage := range []string{"complete", "invalidated", "missing"} {
		t.Run(coverage, func(t *testing.T) {
			terminal, stream, b1, _, _ := newContinuationRedHarness(t, nil)
			turn := policydecision.NewTurn(policydecision.TurnFacts{SessionKnown: true})
			state := conversationprojection.NewDirectiveState(stream.facts.baseline, true)
			if coverage == "invalidated" {
				state.Invalidate(stream.facts.baseline)
			}
			if coverage != "missing" {
				stream.facts.directiveSnapshot = state.Snapshot()
			}
			stream.facts.recvViews.PolicyTurn = turn
			called := false
			stream.recovery.opener = func(ctx context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
				called = true
				facts := requestFacts{recvTurnFacts: req.pinnedFacts}
				if len(facts.conversationProvenance) != 1 || len(facts.baseline.Items) != 2 {
					t.Fatal("real continuation did not project its developer overlay")
				}
				ctx = facts.projectContext(ctx, nil)
				projected, _, err := (&Executor{}).reassertConversationView(ctx, &facts, facts.baseline)
				if err != nil {
					t.Fatal(err)
				}
				got := conversationprojection.DirectiveStateFromContext(ctx).Facts(projected)
				got = policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, got))
				if coverage == "complete" {
					want := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}
					if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position != want {
						t.Errorf("continuation evidence=%+v; want complete ownership of item 1", got)
					}
				} else if got.Complete || got.SourceMappingComplete || len(got.Owned) != 0 {
					t.Errorf("continuation manufactured unavailable evidence: %+v", got)
				}
				return continuationOpenResult(t, b1), nil
			}
			published, err := runContinuationTransaction(policydecision.WithTurn(t.Context(), turn), terminal, stream, continuationIntent())
			if err != nil || !published || !called {
				t.Fatalf("continuation published=%v called=%v err=%v", published, called, err)
			}
			if coverage == "complete" {
				original := state.Facts(stream.facts.ingressCall)
				if !original.Complete || !original.SourceMappingComplete || len(original.Owned) != 0 {
					t.Errorf("continuation mutated its prior snapshot: %+v", original)
				}
			}
		})
	}
}

// A second accepted continuation must rebase the developer overlay it observes
// exactly once, and an unavailable prior coverage must stay unavailable instead
// of being reconstructed from matching positions on the repeat.
func TestContinuationTransaction_RepeatedContinuationsKeepExactDirectiveEvidence(t *testing.T) {
	for _, coverage := range []string{"complete", "invalidated"} {
		t.Run(coverage, func(t *testing.T) {
			terminal, stream, _, _, _ := newContinuationRedHarness(t, nil)
			turn := policydecision.NewTurn(policydecision.TurnFacts{SessionKnown: true})
			state := conversationprojection.NewDirectiveState(stream.facts.baseline, true)
			if coverage == "invalidated" {
				state.Invalidate(stream.facts.baseline)
			}
			stream.facts.directiveSnapshot = state.Snapshot()
			stream.facts.recvViews.PolicyTurn = turn

			opens := 0
			stream.recovery.opener = func(ctx context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
				opens++
				facts := requestFacts{recvTurnFacts: req.pinnedFacts}
				if len(facts.baseline.Items) != 2 || len(facts.conversationProvenance) != 1 {
					t.Fatalf("open %d did not project its developer overlay: %d items, %d provenance", opens, len(facts.baseline.Items), len(facts.conversationProvenance))
				}
				ctx = facts.projectContext(ctx, nil)
				projected, _, err := (&Executor{}).reassertConversationView(ctx, &facts, facts.baseline)
				if err != nil {
					t.Fatal(err)
				}
				got := conversationprojection.DirectiveStateFromContext(ctx).Facts(projected)
				got = policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, got))
				if coverage == "complete" {
					want := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}
					if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position != want {
						t.Errorf("open %d evidence=%+v; want one proxy-owned developer directive at item 1", opens, got)
					}
				} else if got.Complete || got.SourceMappingComplete || len(got.Owned) != 0 {
					t.Errorf("open %d manufactured unavailable evidence: %+v", opens, got)
				}
				return continuationOpenResult(t, stream.attempt.snapshot()), nil
			}
			for open := 1; open <= 2; open++ {
				published, err := runContinuationTransaction(policydecision.WithTurn(t.Context(), turn), terminal, stream, continuationIntent())
				if err != nil || !published {
					t.Fatalf("continuation %d published=%v err=%v", open, published, err)
				}
			}
			if opens != 2 {
				t.Fatalf("continuation opens = %d, want 2", opens)
			}
			frozen := state.Facts(stream.facts.ingressCall)
			if frozen.Complete != (coverage == "complete") || len(frozen.Owned) != 0 {
				t.Errorf("repeat mutated the request's frozen evidence: %+v", frozen)
			}
		})
	}
}

// A continuation that never publishes must not touch the live request's frozen
// directive evidence; only an accepted B2 may carry the rebased coverage.
func TestContinuationTransaction_FailureKeepsFrozenDirectiveEvidence(t *testing.T) {
	terminal, stream, b1, authority, store := newContinuationRedHarness(t, nil)
	turn := policydecision.NewTurn(policydecision.TurnFacts{SessionKnown: true})
	state := conversationprojection.NewDirectiveState(stream.facts.baseline, true)
	stream.facts.directiveSnapshot = state.Snapshot()
	stream.facts.recvViews.PolicyTurn = turn
	baselineItems := len(stream.facts.baseline.Items)
	stream.recovery.opener = func(context.Context, replacementOpenRequest) (replacementOpenResult, error) {
		return replacementOpenResult{}, errors.New("authority admission denied")
	}

	published, err := runContinuationTransaction(policydecision.WithTurn(t.Context(), turn), terminal, stream, continuationIntent())
	assertPrePublicationFailure(t, published, err, "continuation admission failed", terminal, stream, b1, authority, store)
	if current := len(stream.facts.baseline.Items); current != baselineItems {
		t.Fatalf("failed continuation rewrote the live baseline: %d items", current)
	}
	frozen := conversationprojection.DirectiveStateFromSnapshot(stream.facts.directiveSnapshot).Facts(stream.facts.baseline)
	if !frozen.Complete || !frozen.SourceMappingComplete || len(frozen.Owned) != 0 {
		t.Errorf("failed continuation published rebased evidence: %+v", frozen)
	}
}
