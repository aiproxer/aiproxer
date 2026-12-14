package conversationprojection_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// 2601-07 stage 07B: ordered verification of a tool-call AfterMessage anchor.
// The anchor names a complete assistant message carrying tool calls; in the
// ordered call that message is a tool_call span (possibly enveloped with its
// answering results), so its message identity cannot resolve as a plain
// message item. Verification maps the anchor to that span via stable call IDs
// and checks the steering copy sits immediately after the last contiguous
// answering tool result (or after the last tool_call item when no result
// answers), keeping call and output adjacent. A trajectory with no mappable
// tool_call for the anchor's stable IDs fails closed.

// adaptToOrderedItems runs the identity candidate adaptation used for
// OpenResponses-style candidates and asserts the result carries item
// authority. It is a feasibility fixture helper only; ordered verification
// runs on the call itself, never on this result.
func adaptToOrderedItems(t *testing.T, call aipapi.Call) aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(
		aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems),
		aipapi.ReasoningReplaySupport{},
	)
	adapted, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	require.NoError(t, err)
	require.True(t, adapted.HasItemAuthority(), "adaptation must yield item authority")
	return adapted
}

// orderedItemKinds renders the ordered trajectory as role/kind tokens for
// hard-coded order assertions.
func orderedItemKinds(items []aipapi.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		switch it.Kind {
		case aipapi.ItemKindMessage:
			out = append(out, string(it.Role)+":message")
		default:
			out = append(out, string(it.Kind))
		}
	}
	return out
}

// orderedSteeringIndexes locates every injected steering copy in ordered items
// by its hard-coded overlay text.
func orderedSteeringIndexes(t *testing.T, items []aipapi.Item) []int {
	t.Helper()
	var found []int
	for i, it := range items {
		if it.Kind != aipapi.ItemKindMessage || len(it.Content) != 1 {
			continue
		}
		if it.Content[0].Kind == aipapi.ContentPartText && it.Content[0].Text == toolAdjacencySteerText {
			found = append(found, i)
		}
	}
	require.NotEmpty(t, found, "ordered trajectory must contain the steering copies")
	return found
}

// TestVerifyOrderedProjection_ToolCallAnchorPlacement pins the placement: a
// tool-call AfterMessage overlay verifies on the ordered call, with the
// steering copy after the last answering tool result.
func TestVerifyOrderedProjection_ToolCallAnchorPlacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		callIDs   []string
		after     []aipapi.Message
		wantKinds []string
		wantSteer []int
		overlays  int
	}{
		{
			name:      "single_result",
			callIDs:   []string{"c1"},
			after:     []aipapi.Message{toolResultMessage("c1")},
			wantKinds: []string{"user:message", "tool_call", "tool_result", "developer:message", "user:message"},
			wantSteer: []int{3},
			overlays:  1,
		},
		{
			name:      "all_results_one_message",
			callIDs:   []string{"c1", "c2"},
			after:     []aipapi.Message{toolResultMessage("c1", "c2")},
			wantKinds: []string{"user:message", "tool_call", "tool_call", "tool_result", "tool_result", "developer:message", "user:message"},
			wantSteer: []int{5},
			overlays:  1,
		},
		{
			name:      "incomplete_results_follow_last_present",
			callIDs:   []string{"c1", "c2", "c3"},
			after:     []aipapi.Message{toolResultMessage("c1"), toolResultMessage("c3")},
			wantKinds: []string{"user:message", "tool_call", "tool_call", "tool_call", "tool_result", "tool_result", "developer:message", "user:message"},
			wantSteer: []int{6},
			overlays:  1,
		},
		{
			name:      "two_overlays_share_one_tool_anchor",
			callIDs:   []string{"c1"},
			after:     []aipapi.Message{toolResultMessage("c1")},
			wantKinds: []string{"user:message", "tool_call", "tool_result", "developer:message", "developer:message", "user:message"},
			wantSteer: []int{3, 4},
			overlays:  2,
		},
		{
			name:    "non_contiguous_results_end_the_run",
			callIDs: []string{"c1", "c2"},
			after: []aipapi.Message{
				toolResultMessage("c1"),
				textMessage(aipapi.RoleUser, "note"),
				toolResultMessage("c2"),
			},
			wantKinds: []string{"user:message", "tool_call", "tool_call", "tool_result", "developer:message", "user:message", "tool_result", "user:message"},
			wantSteer: []int{4},
			overlays:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			anchor := toolCallMessage(tc.callIDs...)
			messages := append([]aipapi.Message{
				textMessage(aipapi.RoleUser, "u0"),
				anchor,
			}, tc.after...)
			messages = append(messages, textMessage(aipapi.RoleUser, "tail"))
			call := itemsCallFromMessages(nil, messages...)
			call.Tools = []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}}
			overlays := make([]conversationprojection.Overlay, 0, tc.overlays)
			for i := range tc.overlays {
				ov := afterMessageToolOverlay(t, anchor)
				ov.OverlayID = "ov-tool-adapt"
				if i > 0 {
					ov.OverlayID = "ov-tool-adapt-two"
				}
				ov.SlotOrdinal = uint64(i + 1)
				overlays = append(overlays, ov)
			}
			snap := snapshotWithTagsAndOverlays(nil, overlays)

			reasserted, evidence, err := conversationprojection.Project(call, snap)
			require.NoError(t, err)
			require.Len(t, evidence.Provenance, tc.overlays)

			require.Equal(t, tc.wantKinds, orderedItemKinds(reasserted.Items),
				"the ordered call must keep call and output adjacent with steering after")
			require.Equal(t, tc.wantSteer, orderedSteeringIndexes(t, reasserted.Items),
				"the steering copies must sit right after the last answering result")

			require.NoError(t,
				conversationprojection.VerifyOrderedProjection(reasserted, snap, evidence.Provenance),
				"a tool-call anchor must verify at its result-side placement point on the ordered call")
		})
	}
}

// TestVerifyOrderedProjection_ToolAnchorMissingCallFailsClosed pins the
// fail-closed half: when the ordered trajectory has no tool_call for the
// anchor's stable IDs, verification must keep refusing rather than placing
// by guess.
func TestVerifyOrderedProjection_ToolAnchorMissingCallFailsClosed(t *testing.T) {
	t.Parallel()
	anchor := toolCallMessage("c1")
	call := itemsCallFromMessages(nil,
		textMessage(aipapi.RoleUser, "u0"),
		anchor,
		toolResultMessage("c1"),
		textMessage(aipapi.RoleUser, "tail"),
	)
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{afterMessageToolOverlay(t, anchor)})
	reasserted, evidence, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)

	tampered := aipapi.CloneCall(reasserted)
	kept := tampered.Items[:0]
	for _, it := range tampered.Items {
		if it.Kind == aipapi.ItemKindToolCall {
			continue
		}
		kept = append(kept, it)
	}
	tampered.Items = kept

	err = conversationprojection.VerifyOrderedProjection(tampered, snap, evidence.Provenance)
	require.Error(t, err, "an unmappable tool anchor must keep failing closed")
	require.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)
}

// TestVerifyOrderedProjection_PlainAnchorUnchanged guards the existing path:
// a non-tool anchor keeps verifying by identity on the ordered call.
func TestVerifyOrderedProjection_PlainAnchorUnchanged(t *testing.T) {
	t.Parallel()
	anchor := textMessage(aipapi.RoleAssistant, "reply")
	call := itemsCallFromMessages(nil,
		textMessage(aipapi.RoleUser, "u0"),
		anchor,
		textMessage(aipapi.RoleUser, "tail"),
	)
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{afterMessageToolOverlay(t, anchor)})
	reasserted, evidence, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)
	require.Equal(t,
		[]string{"user:message", "assistant:message", "developer:message", "user:message"},
		orderedItemKinds(reasserted.Items))
	require.NoError(t,
		conversationprojection.VerifyOrderedProjection(reasserted, snap, evidence.Provenance),
		"ordinary anchors must keep verifying exactly as before")
}

// TestVerifyOrderedProjection_ToolCallAnchorWithoutResult pins the no-result
// branch: when no tool_result item answers the anchor's calls, the placement
// point is the last anchor tool_call item, so an overlay projected immediately
// after a pending tool call verifies instead of failing closed.
func TestVerifyOrderedProjection_ToolCallAnchorWithoutResult(t *testing.T) {
	t.Parallel()
	anchor := toolCallMessage("c1")
	call := itemsCallFromMessages(nil,
		textMessage(aipapi.RoleUser, "u0"),
		anchor,
		textMessage(aipapi.RoleUser, "tail"),
	)
	call.Tools = []aipapi.ToolDef{{Name: "w", Parameters: []byte(`{}`)}}
	snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{afterMessageToolOverlay(t, anchor)})
	reasserted, evidence, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)
	require.Len(t, evidence.Provenance, 1)
	require.Equal(t, 2, evidence.Provenance[0].InjectedItemIndex,
		"fixture: with no answering result the overlay stays immediately after the anchor")
	require.Equal(t,
		[]string{"user:message", "tool_call", "developer:message", "user:message"},
		orderedItemKinds(reasserted.Items))
	require.NoError(t,
		conversationprojection.VerifyOrderedProjection(reasserted, snap, evidence.Provenance),
		"a pending tool call with no result must verify after its last tool_call item")
}
