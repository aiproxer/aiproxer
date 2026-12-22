package openresponsescompat

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: per-item length measurement runs inside the outbound encode pass and
// its failures keep their own identity. A canceled request context or a local
// spilled-fragment read error must not be reclassified as
// ErrUnrepresentable (a 4xx semantic/capability verdict), and the error chain
// must stay walkable with errors.Is.
// Source: LengthMeasure.EncodedLen returns ctx.Err() and blob errors;
// measure.Prepare on the same measure keeps them unwrapped.
// Mutant: wrap itemLength's error with ErrUnrepresentable and %v -> request
// cancellation becomes a non-retryable unrepresentable request error -> FAIL.
func TestBuildCreateSkeleton_ItemLengthErrorKeepsIdentity2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}},
	}}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}}
	_, err := buildCreateSkeleton(context.Background(), "my-or", testSpec(), call, cand, false, func([]byte) (int, error) {
		return 0, context.Canceled
	})
	if err == nil {
		t.Fatal("expected item length measurement to fail the encode")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("item length error must stay walkable with errors.Is(err, context.Canceled), got %v", err)
	}
	if errors.Is(err, ErrUnrepresentable) {
		t.Fatalf("cancellation must not be reclassified as ErrUnrepresentable, got %v", err)
	}
}
