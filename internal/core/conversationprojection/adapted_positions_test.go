package conversationprojection_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestAdaptedInjectedPositions_ExplicitInstructionEnvelope(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Instructions: []aipapi.Message{textMessage(aipapi.RoleSystem, "active directive")},
		Items:        []aipapi.Item{textItem(aipapi.RoleUser, "u", "hello")},
	}
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{{
		OverlayID: "steer", Active: true, SlotOrdinal: 1,
		Message:   conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering"},
		Placement: conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
	}})
	projected, evidence, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)
	legacy, err := aipapi.ProjectItemsToLegacyView(projected, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	adapted := aipapi.Call{Instructions: legacy.Instructions, Messages: legacy.Messages}
	require.Equal(t, call.Instructions, adapted.Instructions, "explicit instructions prevent hoisting steering out of history")
	positions, err := conversationprojection.VerifyAdaptationPreservesProjectionWithPositions(projected, adapted, snap, evidence.Provenance)
	require.NoError(t, err)
	require.Equal(t, []conversationprojection.InjectedPosition{{OverlayID: "steer", TrajectoryIndex: 1}}, positions)
}
