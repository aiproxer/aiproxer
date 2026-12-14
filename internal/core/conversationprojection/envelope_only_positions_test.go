package conversationprojection_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 2601-07 stage 07A characterization, migrated in stage 07B to the ordered
// single-call verifier: the envelope-only arms (Instructions-only steering
// collection and instruction-region anchor resolution) are reachable through
// the PreviousResponseID envelope-only shape, so the ordered verifier keeps a
// checked envelope representation instead of deleting those arms. These tests
// pin that reachability and the fail-closed edges around it against
// VerifyOrderedProjection / OrderedInjectedPositions.

func envelopeOnlyAnchor(t *testing.T, instr aipapi.Message) conversationprojection.MessageAnchor {
	t.Helper()
	id, err := conversationprojection.MessageIdentityOf(instr)
	require.NoError(t, err)
	return conversationprojection.MessageAnchor{Identity: id, Occurrence: 1}
}

func TestVerifyOrderedProjection_EnvelopeOnlyPreviousResponseIDReachesEnvelopeArms(t *testing.T) {
	t.Parallel()
	instr := textMessage(aipapi.RoleSystem, "You are concise.")
	anchor := envelopeOnlyAnchor(t, instr)
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{{
		OverlayID: "after1", Active: true, SlotOrdinal: 1,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering-after1"},
		Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
	}})

	// Items=nil admits this ordinary call only because PreviousResponseID is set.
	call := aipapi.Call{Instructions: []aipapi.Message{instr}, Items: nil, PreviousResponseID: "resp-earlier"}
	require.NoError(t, call.Validate())
	require.False(t, call.HasItemAuthority())

	projected, ev, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)
	require.False(t, projected.HasItemAuthority(), "after-instruction steering keeps the projected call envelope-only")
	require.Len(t, projected.Instructions, 2)
	require.Len(t, ev.Provenance, 1)
	assert.Equal(t, conversationprojection.PlacementAfterMessage, ev.Provenance[0].ResolvedKind)

	reasserted, rev, err := conversationprojection.Reassert(projected, snap, ev.Provenance, call)
	require.NoError(t, err)
	require.False(t, reasserted.HasItemAuthority())
	require.Len(t, rev.Provenance, 1)

	// Candidate feasibility is retained at the executor seam: a candidate
	// without ordered-item support identity-adapts the envelope-only call
	// (so it reaches ordered verification), while an ordered-items candidate
	// is denied by the feasibility check before verification.
	adapted, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(reasserted), aipapi.LegacyProjectionTarget{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityOpaqueExtensions),
	})
	require.NoError(t, err)
	require.False(t, adapted.HasItemAuthority())
	_, err = aipapi.AdaptCallForCandidate(aipapi.CloneCall(reasserted), aipapi.LegacyProjectionTarget{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems),
	})
	require.Error(t, err, "ordered-items feasibility must still deny the envelope-only shape")

	positions, err := conversationprojection.VerifyOrderedProjectionWithPositions(reasserted, snap, rev.Provenance)
	require.NoError(t, err)
	assert.Equal(t, []conversationprojection.InjectedPosition{{OverlayID: "after1", TrajectoryIndex: 1}}, positions)

	direct, err := conversationprojection.OrderedInjectedPositions(reasserted, rev.Provenance)
	require.NoError(t, err)
	assert.Equal(t, positions, direct)

	// Tampering the envelope steering out of the ordered call fails closed.
	tampered := aipapi.CloneCall(reasserted)
	tampered.Instructions = tampered.Instructions[:1]
	_, err = conversationprojection.VerifyOrderedProjectionWithPositions(tampered, snap, rev.Provenance)
	assert.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)
}

func TestVerifyOrderedProjection_EnvelopeOnlyWithoutPreviousResponseIDFailsClosed(t *testing.T) {
	t.Parallel()
	instr := textMessage(aipapi.RoleSystem, "You are concise.")
	anchor := envelopeOnlyAnchor(t, instr)
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{{
		OverlayID: "after1", Active: true, SlotOrdinal: 1,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering-after1"},
		Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
	}})
	call := aipapi.Call{Instructions: []aipapi.Message{instr}, Items: nil}
	_, _, err := conversationprojection.Project(call, snap)
	assert.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)
}

func TestVerifyOrderedProjection_DecisionAndCrossShapeEdges(t *testing.T) {
	t.Parallel()
	instr := textMessage(aipapi.RoleSystem, "You are concise.")

	// Decision calls carry no trajectory provenance: a steering snapshot
	// cannot project onto one, and an empty snapshot yields no provenance
	// (OrderedInjectedPositions then returns before any envelope arm).
	decision := aipapi.Call{Decision: &aipapi.DecisionRequest{
		Evidence:  json.RawMessage(`{"prompt":"ship?"}`),
		Questions: []aipapi.DecisionQuestion{{ID: "is-ok", Kind: aipapi.DecisionKindNoul}},
	}}
	require.NoError(t, decision.Validate())
	stableSnap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{{
		OverlayID: "stable1", Active: true, SlotOrdinal: 1,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering-stable1"},
		Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
		AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
	}})
	_, _, err := conversationprojection.Project(decision, stableSnap)
	assert.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)

	// Stable-prefix steering on the PreviousResponseID shape projects as
	// item authority. The ordered verifier checks that single call: the
	// item call verifies at its item position, while the same steering
	// presented on an envelope-only call (Items dropped, so the emission
	// is absent from the instruction region) fails closed. The pre-07B
	// two-call mixed-authority pair (envelope-only "before", item
	// "after") is unrepresentable in the single-call API and was never
	// constructed by a production caller: candidate adaptation is the
	// identity, so the verified call always carried the authority the
	// provenance was produced under.
	call := aipapi.Call{Instructions: []aipapi.Message{instr}, Items: []aipapi.Item{}, PreviousResponseID: "resp-earlier"}
	projected, ev, err := conversationprojection.Project(call, stableSnap)
	require.NoError(t, err)
	require.True(t, projected.HasItemAuthority())
	require.Len(t, ev.Provenance, 1)

	positions, err := conversationprojection.OrderedInjectedPositions(projected, ev.Provenance)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	assert.Equal(t, "stable1", positions[0].OverlayID)

	envelopeOnly := aipapi.CloneCall(projected)
	envelopeOnly.Items = nil
	_, err = conversationprojection.OrderedInjectedPositions(envelopeOnly, ev.Provenance)
	assert.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)
	assert.ErrorIs(t, conversationprojection.VerifyOrderedProjection(envelopeOnly, stableSnap, ev.Provenance), conversationprojection.ErrProjectionFailed)
}
