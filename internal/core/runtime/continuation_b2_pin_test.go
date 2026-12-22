package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// TestContinuationTransactionPinsPublishedB2ToProviderBoundSurface proves that
// a semantic continuation of a provider-bound surfaced attempt cannot open a
// different candidate when no stored parent constraint was present. B1's
// request/output surface must constrain B2 admission, otherwise B2 could write
// provider-native output into a record pinned to B1's candidate.
func TestContinuationTransactionPinsPublishedB2ToProviderBoundSurface(t *testing.T) {
	t.Parallel()
	var got *routing.ContinuationConstraint
	var b1 *attemptSession
	terminal, stream, b1, _, _ := newContinuationRedHarness(t, func(ctx context.Context, _ replacementOpenRequest) (replacementOpenResult, error) {
		if c, ok := routing.ContinuationConstraintFromContext(ctx); ok {
			copy := c
			got = &copy
		}
		return continuationOpenResult(t, b1), nil
	})
	b1.setContinuationSurface(routing.ContinuationSurface{
		CandidateKey:  "provider-a:m",
		BackendID:     "provider-a",
		Model:         "m",
		ProviderBound: true,
		NativeRequirements: []aipcont.NativeRequirement{{
			BackendID: "provider-a", Model: "m", Kind: "reasoning",
		}},
	})
	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil {
		t.Fatalf("runContinuationTransaction: %v", err)
	}
	if !published {
		t.Fatal("continuation transaction was not published")
	}
	if got == nil || !got.Lineage.ProviderBound || got.Lineage.ProviderID != "provider-a" || got.Lineage.CandidateKey != "provider-a:m" || got.Lineage.Model != "m" {
		t.Fatalf("continuation open constraint = %+v, want provider-a:m pin from B1 surface", got)
	}
	if len(got.NativeRequirements) != 1 || got.NativeRequirements[0].BackendID != "provider-a" {
		t.Fatalf("continuation open native requirements = %+v, want B1 native requirements", got.NativeRequirements)
	}
	other := routing.AttemptCandidate{Key: "provider-b:m", Primary: routing.Primary{Backend: "provider-b", Model: "m"}}
	if err := routing.CheckContinuationCandidate(*got, other); !errors.Is(err, routing.ErrContinuationCandidatePinned) {
		t.Fatalf("different B2 candidate err = %v, want ErrContinuationCandidatePinned", err)
	}
}

// TestContinuationTransactionPinSurvivesSecondSemanticContinuation proves
// the pin derived from B1's surface is carried into the published B2
// attempt, so a further semantic continuation (B3) is still constrained to
// B1's candidate even when B2 itself produced no new native evidence.
func TestContinuationTransactionPinSurvivesSecondSemanticContinuation(t *testing.T) {
	t.Parallel()
	var constraints []*routing.ContinuationConstraint
	var b1 *attemptSession
	terminal, stream, b1, _, _ := newContinuationRedHarness(t, func(ctx context.Context, _ replacementOpenRequest) (replacementOpenResult, error) {
		if c, ok := routing.ContinuationConstraintFromContext(ctx); ok {
			copy := c
			constraints = append(constraints, &copy)
		} else {
			constraints = append(constraints, nil)
		}
		return continuationOpenResult(t, b1), nil
	})
	b1.setContinuationSurface(routing.ContinuationSurface{
		CandidateKey:  "provider-a:m",
		BackendID:     "provider-a",
		Model:         "m",
		ProviderBound: true,
		NativeRequirements: []aipcont.NativeRequirement{{
			BackendID: "provider-a", Model: "m", Kind: "reasoning",
		}},
	})
	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil {
		t.Fatalf("first runContinuationTransaction: %v", err)
	}
	if !published {
		t.Fatal("first continuation transaction was not published")
	}
	published, err = runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil {
		t.Fatalf("second runContinuationTransaction: %v", err)
	}
	if !published {
		t.Fatal("second continuation transaction was not published")
	}
	if len(constraints) != 2 || constraints[1] == nil || !constraints[1].Lineage.ProviderBound || constraints[1].Lineage.ProviderID != "provider-a" || constraints[1].Lineage.CandidateKey != "provider-a:m" {
		t.Fatalf("second continuation constraint = %+v, want provider-a:m pin carried from first publication", constraints)
	}
}
