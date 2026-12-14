package conversationprojection_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func probeItemTexts(call aipapi.Call) []string {
	var out []string
	for _, m := range call.Instructions {
		if len(m.Parts) > 0 {
			out = append(out, "instr:"+m.Parts[0].Text)
		}
	}
	for _, it := range call.Items {
		switch it.Kind {
		case aipapi.ItemKindMessage:
			text := ""
			if len(it.Content) > 0 {
				text = it.Content[0].Text
			}
			out = append(out, "item:"+text)
		case aipapi.ItemKindToolCall:
			out = append(out, "call:"+it.ToolCall.CallID)
		case aipapi.ItemKindToolResult:
			out = append(out, "result:"+it.ToolResult.CallID)
		default:
			out = append(out, "kind:"+string(it.Kind))
		}
	}
	return out
}

func TestOrdinaryProjection_ExclusionSteeringProvenanceTail(t *testing.T) {
	t.Parallel()
	sys := textMessage(aipapi.RoleSystem, "sys")
	secret := textMessage(aipapi.RoleUser, "secret")
	hello := textMessage(aipapi.RoleUser, "hello")
	reply := textMessage(aipapi.RoleAssistant, "reply")
	tail := textMessage(aipapi.RoleUser, "tail")
	helloAnchor := conversationprojection.MessageAnchor{Identity: mustIdentityForMsg(t, hello), Occurrence: 1}
	snap := snapshotWithTagsAndOverlays(
		[]conversationprojection.Tag{{Identity: mustIdentityForMsg(t, secret), Reason: "probe"}},
		[]conversationprojection.Overlay{
			{
				OverlayID: "ov-stable", Revision: 2, SlotOrdinal: 1, Active: true,
				Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "stable-steer"},
				Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
				AnchorMissingPolicy: conversationprojection.AnchorStablePrefixFallback,
			},
			{
				OverlayID: "ov-after", Revision: 3, SlotOrdinal: 2, Active: true,
				Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleUser, Text: "after-steer"},
				Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &helloAnchor},
				AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
			},
		},
	)
	normalized := itemsCallFromMessages([]aipapi.Message{sys}, secret, hello, reply, tail)

	projected, evidence, err := conversationprojection.Project(normalized, snap)
	require.NoError(t, err)
	require.Equal(t, 1, evidence.FilteredCount)
	require.Equal(t, 2, evidence.InjectedCount)
	texts := probeItemTexts(projected)
	require.NotContains(t, texts, "item:secret")
	require.Contains(t, texts, "item:stable-steer")
	require.Contains(t, texts, "item:after-steer")
	helloIdx, afterIdx := -1, -1
	for i, text := range texts {
		if text == "item:hello" {
			helloIdx = i
		}
		if text == "item:after-steer" {
			afterIdx = i
		}
	}
	require.Equal(t, helloIdx+1, afterIdx, "after-message overlay must follow its anchor: %v", texts)

	require.Len(t, evidence.Provenance, 2)
	afterProv := evidence.Provenance[1]
	require.Equal(t, "ov-after", afterProv.OverlayID)
	require.Equal(t, conversationprojection.PlacementAfterMessage, afterProv.ResolvedKind)
	require.NotNil(t, afterProv.ResolvedAnchor)
	require.Equal(t, helloAnchor, *afterProv.ResolvedAnchor)
	require.Equal(t, mustIdentityForMsg(t, textMessage(aipapi.RoleUser, "after-steer")), afterProv.InjectedIdentity)

	filtered, err := conversationprojection.FilterNeverBackend(normalized, snap)
	require.NoError(t, err)
	require.NotContains(t, probeItemTexts(filtered), "item:secret")
	require.NotContains(t, probeItemTexts(filtered), "item:stable-steer")
	require.NotContains(t, probeItemTexts(filtered), "item:after-steer")

	tailAnchor, err := conversationprojection.ResolveAfterIngressTailAnchor(normalized, snap)
	require.NoError(t, err)
	require.Equal(t, mustIdentityForMsg(t, tail), tailAnchor.Identity)
	require.Equal(t, uint32(1), tailAnchor.Occurrence)

	reasserted, _, err := conversationprojection.Reassert(projected, snap, evidence.Provenance, filtered)
	require.NoError(t, err)
	count := 0
	for _, text := range probeItemTexts(reasserted) {
		if text == "item:after-steer" {
			count++
		}
	}
	require.Equal(t, 1, count, "reassert must keep exactly one injected copy")
}

func TestOrdinaryProjection_ToolAdjacencyAndEdgeVerify(t *testing.T) {
	t.Parallel()
	anchorMsg := toolCallMessage("c1")
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{afterMessageToolOverlay(t, anchorMsg)})
	normalized := itemsCallFromMessages(nil,
		textMessage(aipapi.RoleUser, "u0"),
		anchorMsg,
		toolResultMessage("c1"),
		textMessage(aipapi.RoleUser, "tail"),
	)
	normalized.Tools = []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}}

	projected, evidence, err := conversationprojection.Project(normalized, snap)
	require.NoError(t, err)
	require.Len(t, evidence.Provenance, 1)
	require.NotNil(t, evidence.Provenance[0].ResolvedAnchor)
	require.Equal(t, mustIdentityForMsg(t, anchorMsg), evidence.Provenance[0].ResolvedAnchor.Identity)

	texts := probeItemTexts(projected)
	callIdx, resultIdx, steerIdx := -1, -1, -1
	for i, text := range texts {
		switch text {
		case "call:c1":
			callIdx = i
		case "result:c1":
			resultIdx = i
		case "item:" + toolAdjacencySteerText:
			steerIdx = i
		}
	}
	require.GreaterOrEqual(t, callIdx, 0, "%v", texts)
	require.Greater(t, resultIdx, callIdx, "%v", texts)
	require.Greater(t, steerIdx, resultIdx, "overlay must not split call from result: %v", texts)

	resultTag := mustIdentityForMsg(t, toolResultMessage("c1"))
	filteredResult, err := conversationprojection.FilterNeverBackend(normalized, snapshotWithTagsAndOverlays([]conversationprojection.Tag{{Identity: resultTag, Reason: "probe"}}, nil))
	require.NoError(t, err)
	require.NotContains(t, probeItemTexts(filteredResult), "result:c1")
}

func TestOrdinaryProjection_DirectiveOwnershipInstructionOverlay(t *testing.T) {
	t.Parallel()
	sys := textMessage(aipapi.RoleSystem, "sys")
	sysAnchor := conversationprojection.MessageAnchor{Identity: mustIdentityForMsg(t, sys), Occurrence: 1}
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{
		{
			OverlayID: "ov-instr", Revision: 1, SlotOrdinal: 1, Active: true,
			Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleDeveloper, Text: "instr-steer"},
			Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &sysAnchor},
			AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
		},
	})
	normalized := itemsCallFromMessages([]aipapi.Message{sys}, textMessage(aipapi.RoleUser, "hello"))
	projected, evidence, err := conversationprojection.Project(normalized, snap)
	require.NoError(t, err)
	require.Len(t, projected.Instructions, 2)
	require.Equal(t, "instr-steer", projected.Instructions[1].Parts[0].Text)

	state := conversationprojection.NewDirectiveState(normalized, true)
	require.NotNil(t, state)
	ctx := conversationprojection.WithDirectiveState(context.Background(), state)
	conversationprojection.ApplyDirectiveProjection(ctx, normalized, projected, evidence, false)
	facts := state.Facts(projected)
	require.True(t, facts.Complete)
	require.Len(t, facts.Owned, 1)
	require.Equal(t, policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: 1}, facts.Owned[0].Position)
	require.NotZero(t, facts.Owned[0].ID)
}
