package conversationprojection

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveEvidence_InvalidReceiptPoisonsPriorPreservation(t *testing.T) {
	call := directiveItemCall()
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
	scoped, capture := BeginDirectiveMutation(ctx, call)
	if !policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{PreservesExisting: true, PreservesSourceMapping: true}) {
		t.Fatal("valid preservation refused")
	}
	if policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{Emitted: []policydecision.DirectivePosition{{Region: policydecision.DirectiveRegionItems, Index: -1}}}) {
		t.Fatal("invalid receipt accepted")
	}
	capture.Commit(ctx, call)
	if facts := state.Facts(call); facts.Complete || facts.SourceMappingComplete {
		t.Fatal("malformed producer retained coverage")
	}
}

func directiveItemCall() aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
}

func TestDirectiveEvidence_AcceptsOnlyLiveCommittedProducer(t *testing.T) {
	call := directiveItemCall()
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
	scoped, capture := BeginDirectiveMutation(ctx, call)
	call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "proxy directive"}}})
	pos := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}
	report := policydecision.DirectiveMutation{Emitted: []policydecision.DirectivePosition{pos}, PreservesExisting: true, PreservesSourceMapping: true}
	if !policydecision.ReportDirectiveMutation(scoped, report) {
		t.Fatal("receipt refused")
	}
	capture.Commit(ctx, call)
	got := state.Facts(call)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position != pos {
		t.Fatalf("facts=%+v", got)
	}
	if policydecision.ReportDirectiveMutation(scoped, report) {
		t.Fatal("late receipt accepted")
	}
	// A new invocation cannot infer preservation from an identical-looking call.
	_, unknown := BeginDirectiveMutation(ctx, call)
	unknown.Commit(ctx, call)
	if facts := state.Facts(call); facts.Complete || facts.SourceMappingComplete {
		t.Fatal("unknown mutator fabricated preservation")
	}
}

func TestDirectiveEvidence_RollbackAndForkIsolation(t *testing.T) {
	call := directiveItemCall()
	state := NewDirectiveState(call, true)
	fork := DirectiveStateFromSnapshot(state.Snapshot())
	ctx := WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), fork)
	scoped, capture := BeginDirectiveMutation(ctx, call)
	policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{PreservesExisting: true, PreservesSourceMapping: true})
	capture.Discard()
	if policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{}) {
		t.Fatal("rolled back receipt accepted")
	}
	fork.Invalidate(call)
	if !state.Facts(call).SourceMappingComplete {
		t.Fatal("candidate invalidated request")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if policydecision.ReportDirectiveMutation(canceled, policydecision.DirectiveMutation{}) {
		t.Fatal("canceled receipt accepted")
	}
}

func TestDirectiveEvidence_ProjectionOwnsOnlyInjectedOccurrence(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same text"}}},
	}}
	anchor, err := ItemIdentityOf(call.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{StateRevision: 1, Steering: []Overlay{{OverlayID: "trusted-steering", Revision: 1, SlotOrdinal: 1, Active: true, Message: OverlayMessage{Role: aipapi.RoleDeveloper, Text: "same text"}, Placement: Placement{Kind: PlacementAfterMessage, Anchor: &MessageAnchor{Identity: anchor, Occurrence: 1}}, AnchorMissingPolicy: AnchorFailClosed}}}
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(t.Context(), state)
	after, ev, err := Project(call, snap)
	if err != nil {
		t.Fatal(err)
	}
	ApplyDirectiveProjection(ctx, call, after, ev, false)
	want := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}
	got := state.Facts(after)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position != want {
		t.Fatalf("actual projection facts=%+v", got)
	}
	reasserted, next, err := Reassert(after, snap, ev.Provenance, call)
	if err != nil {
		t.Fatal(err)
	}
	ApplyDirectiveProjection(ctx, after, reasserted, next, true)
	got = state.Facts(reasserted)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position != want {
		t.Fatalf("actual reassertion facts=%+v", got)
	}
}
