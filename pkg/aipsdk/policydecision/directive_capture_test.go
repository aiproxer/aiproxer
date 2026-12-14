package policydecision_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveIngress_BindsExactCallAndConsumesOnce(t *testing.T) {
	call, other := &aipapi.Call{}, &aipapi.Call{}
	ctx := policydecision.WithDirectiveIngress(t.Context(), call, true)
	if policydecision.TakeDirectiveIngress(ctx, other) {
		t.Fatal("identical different call acquired proof")
	}
	if policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("mismatched consumption left reusable proof")
	}
	ctx = policydecision.WithDirectiveIngress(t.Context(), call, true)
	if !policydecision.TakeDirectiveIngress(ctx, call) || policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("proof was not consumed exactly once")
	}
	canceled, cancel := context.WithCancel(policydecision.WithDirectiveIngress(t.Context(), call, true))
	cancel()
	if policydecision.TakeDirectiveIngress(canceled, call) {
		t.Fatal("canceled ingress retained coverage")
	}
	if policydecision.TakeDirectiveIngress(t.Context(), call) || policydecision.TakeDirectiveIngress(policydecision.WithDirectiveIngress(t.Context(), nil, true), nil) {
		t.Fatal("missing ingress acquired coverage")
	}
}

func TestDirectiveIngress_ItemAuthorityWithInstructionsEnvelope(t *testing.T) {
	call := &aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser}},
	}
	ctx := policydecision.WithDirectiveIngress(t.Context(), call, true)
	if !policydecision.TakeDirectiveIngress(ctx, call) || policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("item-authority ingress with an Instructions envelope was not consumed exactly once")
	}
	ctx = policydecision.WithDirectiveIngress(t.Context(), call, true)
	call.Instructions[0].Role = aipapi.RoleDeveloper
	if policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("stale Instructions mapping was accepted")
	}
	call.Instructions[0].Role = aipapi.RoleSystem
	ctx = policydecision.WithDirectiveIngress(t.Context(), call, true)
	call.Items[0].Role = aipapi.RoleSystem
	if policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("stale item mapping was accepted")
	}
}

func TestDirectiveRegions_MessagesRegionPositionRejected(t *testing.T) {
	turnCtx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	var receipts []policydecision.DirectiveMutation
	scoped := policydecision.WithDirectiveReporter(turnCtx, func(r policydecision.DirectiveMutation) bool {
		receipts = append(receipts, r)
		return true
	})
	legacy := policydecision.DirectiveMutation{
		PreservesExisting: true,
		Emitted:           []policydecision.DirectivePosition{{Region: aipapi.AuthorityMessages, Index: 0}},
	}
	if policydecision.ReportDirectiveMutation(scoped, legacy) {
		t.Fatal("legacy-message region receipt was accepted")
	}
	if len(receipts) != 1 || receipts[0].PreservesExisting || len(receipts[0].Emitted) != 0 {
		t.Fatalf("malformed receipt was not reduced to unavailable: %+v", receipts)
	}
	for _, region := range []policydecision.DirectiveRegion{policydecision.DirectiveRegionItems, policydecision.DirectiveRegionInstructions} {
		report := policydecision.DirectiveMutation{
			PreservesExisting: true,
			Emitted:           []policydecision.DirectivePosition{{Region: region, Index: 0}},
		}
		if !policydecision.ReportDirectiveMutation(scoped, report) {
			t.Fatalf("region %d receipt was refused", region)
		}
	}
}

func TestDirectiveOwnership_MessagesRegionUnavailable(t *testing.T) {
	turnCtx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	legacy := policydecision.WithDirectiveOwnership(turnCtx, policydecision.DirectiveOwnership{
		Complete: true,
		Owned:    []policydecision.OwnedDirective{{ID: 1, Position: policydecision.DirectivePosition{Region: aipapi.AuthorityMessages, Index: 0}}},
	})
	if got := policydecision.DirectiveOwnershipFromContext(legacy); got.Complete || len(got.Owned) != 0 {
		t.Fatalf("legacy-message region ownership retained coverage: %+v", got)
	}
	for _, region := range []policydecision.DirectiveRegion{policydecision.DirectiveRegionItems, policydecision.DirectiveRegionInstructions} {
		facts := policydecision.WithDirectiveOwnership(turnCtx, policydecision.DirectiveOwnership{
			Complete: true,
			Owned:    []policydecision.OwnedDirective{{ID: 1, Position: policydecision.DirectivePosition{Region: region, Index: 0}}},
		})
		got := policydecision.DirectiveOwnershipFromContext(facts)
		if !got.Complete || len(got.Owned) != 1 || got.Owned[0].Position.Region != region {
			t.Fatalf("region %d ownership lost coverage: %+v", region, got)
		}
	}
}

func TestDirectiveMutation_MissingTurnCannotReport(t *testing.T) {
	scoped := policydecision.WithDirectiveReporter(t.Context(), func(policydecision.DirectiveMutation) bool { return true })
	if policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{PreservesExisting: true}) {
		t.Fatal("unbound reporter minted evidence")
	}
}

func TestDirectiveMutation_ReportsDetachedOnlyInLiveScope(t *testing.T) {
	pos := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}
	input := policydecision.DirectiveMutation{Emitted: []policydecision.DirectivePosition{pos}, PreservesExisting: true, PreservesSourceMapping: true}
	calls := 0
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	scoped := policydecision.WithDirectiveReporter(ctx, func(r policydecision.DirectiveMutation) bool {
		calls++
		if calls == 2 {
			if r.PreservesExisting || r.PreservesSourceMapping || len(r.Emitted) != 0 {
				t.Fatal("malformed receipt was not reduced to unavailable")
			}
			return false
		}
		if !r.PreservesExisting || !r.PreservesSourceMapping || r.Emitted[0] != pos {
			t.Fatalf("wrong receipt: %+v", r)
		}
		r.Emitted[0].Index = 99
		return true
	})
	if !policydecision.ReportDirectiveMutation(scoped, input) || calls != 1 || input.Emitted[0].Index != 1 {
		t.Fatal("receipt not detached")
	}
	other := policydecision.WithTurn(scoped, policydecision.NewTurn(policydecision.TurnFacts{}))
	canceled, cancel := context.WithCancel(scoped)
	cancel()
	for _, c := range []context.Context{nil, ctx, other, canceled} {
		if policydecision.ReportDirectiveMutation(c, input) {
			t.Fatal("report escaped live capture scope")
		}
	}
	input.Emitted[0].Index = -1
	if policydecision.ReportDirectiveMutation(scoped, input) || calls != 2 {
		t.Fatal("invalid receipt reached runner")
	}
}
