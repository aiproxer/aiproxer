package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestProviderInstructionsChanged_ItemInstructionEnvelope(t *testing.T) {
	t.Parallel()
	before := instructionCall("first", "hello")
	before.Items = append([]aipapi.Item{textMessageItem(aipapi.RoleSystem, "in-input directive")}, before.Items...)
	after := aipapi.CloneCall(before)
	after.Instructions[0].Parts[0].Text = "other"
	require.Len(t, providerInstructions(before), 2)
	require.True(t, providerInstructionsChanged(before, nil, conversationprojection.Snapshot{}, after, nil, conversationprojection.Snapshot{}))
	key := seamTestKey()
	first, ok := digestWithoutProjectionEvidence(before, key)
	require.True(t, ok)
	second, ok := digestWithoutProjectionEvidence(after, key)
	require.True(t, ok)
	require.NotEqual(t, first, second, "digest must include the explicit instruction envelope")
	grown := aipapi.CloneCall(before)
	grown.Items = append(grown.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "u2", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "more"}}})
	third, ok := digestWithoutProjectionEvidence(grown, key)
	require.True(t, ok)
	require.Equal(t, first, third, "ordinary history growth must not change instruction identity")
	reused, ok := systemPromptDigestReusing(before, nil, key, odiSeamLeaves(before, key))
	require.True(t, ok)
	require.Equal(t, first, reused, "seam leaves are indexed after the normalized instruction envelope")
}

// TestProviderInstructionsChanged_EnvelopeOnlyPlacementMove pins the 2601-07
// stage 07B fix: cleanedTrajectory must emit envelope slots for envelope-only
// calls (Items=nil) instead of an empty trajectory, so a genuine placement
// move of envelope content is detected even when the extracted
// system/developer instructions are unchanged. A volatile (user-role)
// overlay emission moving inside the envelope is not an instruction move:
// it is removed by its exact projected position, exactly as in item space.
func TestProviderInstructionsChanged_EnvelopeOnlyPlacementMove(t *testing.T) {
	t.Parallel()
	envelopeOnly := func(messages ...aipapi.Message) aipapi.Call {
		return aipapi.Call{Instructions: messages, Items: nil, PreviousResponseID: "resp-earlier"}
	}
	sys := aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be terse")}}
	user := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}

	before := envelopeOnly(user, sys)
	after := envelopeOnly(sys, user)
	require.Equal(t, providerInstructions(before), providerInstructions(after),
		"fixture: extracted instructions are identical, so only trajectory placement can differ")
	require.True(t, providerInstructionsChanged(before, nil, conversationprojection.Snapshot{}, after, nil, conversationprojection.Snapshot{}),
		"an envelope placement move must be detected for envelope-only calls")
	require.False(t, providerInstructionsChanged(before, nil, conversationprojection.Snapshot{}, envelopeOnly(user, sys), nil, conversationprojection.Snapshot{}),
		"an unchanged envelope-only trajectory must not read as a move")

	memo := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("thinker memo")}}
	provAt := func(trajIdx int) []conversationprojection.OverlayProvenance {
		idx := trajIdx
		return []conversationprojection.OverlayProvenance{{
			OverlayID: "memo", InjectedAuthority: "envelope",
			InjectedEnvelopeIndex:   &idx,
			InjectedTrajectoryIndex: trajIdx,
		}}
	}
	snap := conversationprojection.Snapshot{Steering: []conversationprojection.Overlay{{
		OverlayID: "memo", Active: true,
		Message: conversationprojection.OverlayMessage{Role: aipapi.RoleUser, Text: "thinker memo"},
	}}}
	memoBefore := envelopeOnly(sys, memo)
	memoAfter := envelopeOnly(memo, sys)
	require.False(t, providerInstructionsChanged(memoBefore, provAt(1), snap, memoAfter, provAt(0), snap),
		"a volatile envelope emission move must be removed by its projected position")
}
