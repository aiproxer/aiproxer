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

func TestDirectiveIngress_StaleRoleMappingIsUnavailable(t *testing.T) {
	call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser}}}
	ctx := policydecision.WithDirectiveIngress(t.Context(), call, true)
	call.Messages[0].Role = aipapi.RoleSystem
	if policydecision.TakeDirectiveIngress(ctx, call) {
		t.Fatal("stale source mapping was accepted")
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
