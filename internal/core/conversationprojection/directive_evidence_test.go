package conversationprojection

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveEvidence_InvalidReceiptPoisonsPriorPreservation(t *testing.T) {
	call := directiveCall()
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

func TestDirectiveEvidence_ActualAdaptationRetainsExactOccurrence(t *testing.T) {
	call := directiveCall()
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
	scoped, capture := BeginDirectiveMutation(ctx, call)
	call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("proxy directive")}})
	policydecision.ReportDirectiveMutation(scoped, policydecision.DirectiveMutation{PreservesExisting: true, PreservesSourceMapping: true, Emitted: []policydecision.DirectivePosition{{Region: policydecision.DirectiveRegionMessages, Index: 1}}})
	capture.Commit(ctx, call)
	id := state.Facts(call).Owned[0].ID
	itemTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.BackendCaps{aipapi.CapabilityOrderedItems: {}}, aipapi.ReasoningReplaySupport{})
	items, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, itemTarget)
	if err != nil {
		t.Fatal(err)
	}
	ApplyDirectiveAdaptation(ctx, call, items, positions, nil)
	got := state.Facts(items)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].ID != id || got.Owned[0].Position != (policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 1}) {
		t.Fatalf("items=%+v", got)
	}
	legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	legacy, positions, err := aipapi.AdaptCallForCandidateWithPositions(items, legacyTarget)
	if err != nil {
		t.Fatal(err)
	}
	ApplyDirectiveAdaptation(ctx, items, legacy, positions, nil)
	got = state.Facts(legacy)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].ID != id || got.Owned[0].Position != (policydecision.DirectivePosition{Region: policydecision.DirectiveRegionMessages, Index: 1}) {
		t.Fatalf("legacy=%+v", got)
	}
	snapshot := state.Snapshot()
	fork := DirectiveStateFromSnapshot(snapshot)
	fork.Invalidate(legacy)
	if !DirectiveStateFromSnapshot(snapshot).Facts(legacy).Complete {
		t.Fatal("attempt mutation changed immutable ingress snapshot")
	}
}

func TestDirectiveEvidence_AdaptationUsesProjectionVerification(t *testing.T) {
	call := directiveCall()
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	if err != nil {
		t.Fatal(err)
	}
	call.Items, call.Messages = items, nil
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(t.Context(), state)
	snap := Snapshot{StateRevision: 1, Steering: []Overlay{{
		OverlayID: "prefix", Revision: 1, SlotOrdinal: 1, Active: true,
		Message:   OverlayMessage{Role: aipapi.RoleDeveloper, Text: "prefix"},
		Placement: Placement{Kind: PlacementStablePrefix}, AnchorMissingPolicy: AnchorFailClosed,
	}}}
	projected, evidence, err := Project(call, snap)
	if err != nil {
		t.Fatal(err)
	}
	ApplyDirectiveProjection(ctx, call, projected, evidence, false)
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	adapted, destinations, err := aipapi.AdaptCallForCandidateWithPositions(projected, target)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyAdaptationPreservesProjectionWithPositions(projected, adapted, snap, evidence.Provenance)
	if err != nil || len(verified) != 1 {
		t.Fatalf("verified positions=%v err=%v", verified, err)
	}
	ApplyDirectiveAdaptation(ctx, projected, adapted, destinations, verified)
	got := state.Facts(adapted)
	if !got.Complete || !got.SourceMappingComplete || len(got.Owned) != 1 || got.Owned[0].Position.Index != verified[0].TrajectoryIndex {
		t.Fatalf("adapted fact=%+v", got)
	}
}

func TestDirectiveEvidence_RawResultExpansionKeepsCoverageUnavailable(t *testing.T) {
	for _, spilled := range []bool{false, true} {
		call := directiveCall()
		call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("directive")}}}
		p := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", Content: []byte(`{"ok":true}`)}
		if spilled {
			p.Content = nil
			p.ContentBlob, _ = blobfixture.New(t, `{"ok":true}`)
		}
		call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{p, p}})
		state := NewDirectiveState(call, true)
		ctx := WithDirectiveState(t.Context(), state)
		target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
		after, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
		if err != nil {
			t.Fatal(err)
		}
		if positions != nil {
			t.Fatal("tool expansion invented source correspondence")
		}
		ApplyDirectiveAdaptation(ctx, call, after, positions, nil)
		if facts := state.Facts(after); facts.Complete || facts.SourceMappingComplete || len(facts.Owned) != 0 {
			t.Fatalf("raw storage fabricated directive coverage: %+v", facts)
		}
	}
}

func directiveCall() aipapi.Call {
	return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}}
}

func TestDirectiveEvidence_AcceptsOnlyLiveCommittedProducer(t *testing.T) {
	call := directiveCall()
	state := NewDirectiveState(call, true)
	ctx := WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
	scoped, capture := BeginDirectiveMutation(ctx, call)
	call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleDeveloper})
	pos := policydecision.DirectivePosition{Region: policydecision.DirectiveRegionMessages, Index: 1}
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
	call := directiveCall()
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
	for _, items := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "items"}[items], func(t *testing.T) {
			call := directiveCall()
			call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("same text")}})
			anchor, err := MessageIdentityOf(call.Messages[0])
			if err != nil {
				t.Fatal(err)
			}
			region := policydecision.DirectiveRegionMessages
			if items {
				projected, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
				if err != nil {
					t.Fatal(err)
				}
				call.Items = projected
				call.Messages = nil
				anchor, err = ItemIdentityOf(call.Items[0])
				if err != nil {
					t.Fatal(err)
				}
				region = policydecision.DirectiveRegionItems
			}
			snap := Snapshot{StateRevision: 1, Steering: []Overlay{{OverlayID: "trusted-steering", Revision: 1, SlotOrdinal: 1, Active: true, Message: OverlayMessage{Role: aipapi.RoleDeveloper, Text: "same text"}, Placement: Placement{Kind: PlacementAfterMessage, Anchor: &MessageAnchor{Identity: anchor, Occurrence: 1}}, AnchorMissingPolicy: AnchorFailClosed}}}
			state := NewDirectiveState(call, true)
			ctx := WithDirectiveState(t.Context(), state)
			after, ev, err := Project(call, snap)
			if err != nil {
				t.Fatal(err)
			}
			ApplyDirectiveProjection(ctx, call, after, ev, false)
			want := policydecision.DirectivePosition{Region: region, Index: 1}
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
		})
	}
}
