package policydecision_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveOwnership_DetachesAndBindsToTurn(t *testing.T) {
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	original := policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1, Position: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 2}}}}
	scoped := policydecision.WithDirectiveOwnership(ctx, original)
	original.Owned[0].ID = 99
	first := policydecision.DirectiveOwnershipFromContext(scoped)
	if !first.Complete || len(first.Owned) != 1 || first.Owned[0].ID != 1 {
		t.Fatalf("construction leaked mutation: %+v", first)
	}
	first.Owned[0].Position.Index = 99
	second := policydecision.DirectiveOwnershipFromContext(scoped)
	if second.Owned[0].Position.Index != 2 {
		t.Fatal("reader mutated another consumer's evidence")
	}
	other := policydecision.WithTurn(scoped, policydecision.NewTurn(policydecision.TurnFacts{}))
	if got := policydecision.DirectiveOwnershipFromContext(other); got.Complete || len(got.Owned) > 0 {
		t.Fatal("another turn inherited ownership")
	}
}

func TestDirectiveOwnership_UnavailableIsNotAuthoritativeEmpty(t *testing.T) {
	for _, ctx := range []context.Context{nil, context.Background()} {
		got := policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, policydecision.DirectiveOwnership{Complete: true}))
		if got.Complete {
			t.Fatal("absent turn acquired authoritative evidence")
		}
	}
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	if policydecision.DirectiveOwnershipFromContext(ctx).Complete {
		t.Fatal("missing fact became complete")
	}
	if !policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, policydecision.DirectiveOwnership{Complete: true})).Complete {
		t.Fatal("authoritative empty evidence lost")
	}
}

func TestDirectiveOwnership_MalformedOrPartialEvidenceCannotExempt(t *testing.T) {
	pos := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 0}
	for _, tc := range []struct {
		name  string
		facts policydecision.DirectiveOwnership
	}{
		{"partial", policydecision.DirectiveOwnership{Owned: []policydecision.OwnedDirective{{ID: 1, Position: pos}}}},
		{"zero identity", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{Position: pos}}}},
		{"unknown region", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1}}}},
		{"negative index", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1, Position: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: -1}}}}},
		{"over bound", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1, Position: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: aipapi.MaxItems}}}}},
		{"duplicate occurrence", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1, Position: pos}, {ID: 2, Position: pos}}}},
		{"duplicate identity", policydecision.DirectiveOwnership{Complete: true, Owned: []policydecision.OwnedDirective{{ID: 1, Position: pos}, {ID: 1, Position: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
			got := policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, tc.facts))
			if got.Complete || len(got.Owned) > 0 {
				t.Fatalf("malformed evidence published: %+v", got)
			}
		})
	}
}
