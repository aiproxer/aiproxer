package policydecision_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveOwnership_SourceMappingIsIndependentOfOwnership(t *testing.T) {
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	for _, ownedComplete := range []bool{false, true} {
		for _, sourceComplete := range []bool{false, true} {
			facts := policydecision.DirectiveOwnership{Complete: ownedComplete, SourceMappingComplete: sourceComplete}
			got := policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, facts))
			if got.Complete != ownedComplete || got.SourceMappingComplete != sourceComplete {
				t.Fatalf("independent coverage lost: input=%+v output=%+v", facts, got)
			}
		}
	}
	facts := policydecision.DirectiveOwnership{Complete: true, SourceMappingComplete: true, Owned: []policydecision.OwnedDirective{{ID: 0}}}
	got := policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(ctx, facts))
	if got.Complete || len(got.Owned) != 0 || !got.SourceMappingComplete {
		t.Fatalf("malformed ownership must not certify exemptions or erase independent source evidence: %+v", got)
	}
	other := policydecision.WithTurn(policydecision.WithDirectiveOwnership(ctx, policydecision.DirectiveOwnership{SourceMappingComplete: true}), policydecision.NewTurn(policydecision.TurnFacts{}))
	if policydecision.DirectiveOwnershipFromContext(other).SourceMappingComplete {
		t.Fatal("source coverage crossed turn boundary")
	}
	if policydecision.DirectiveOwnershipFromContext(policydecision.WithDirectiveOwnership(t.Context(), policydecision.DirectiveOwnership{SourceMappingComplete: true})).SourceMappingComplete {
		t.Fatal("unbound source evidence became turn authority")
	}
}
