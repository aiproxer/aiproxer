package conversationprojection_test

import (
	"encoding/json"
	"os"
	"testing"

	cp "github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func groupedPredecessor(t *testing.T) (aipapi.Call, cp.Snapshot, cp.MessageIdentity) {
	t.Helper()
	b, err := os.ReadFile("testdata/grouped_predecessor.json")
	require.NoError(t, err)
	var pin struct {
		Producer      string             `json:"producer"`
		Call          aipapi.Call        `json:"call"`
		Snapshot      cp.Snapshot        `json:"snapshot"`
		FirstFragment cp.MessageIdentity `json:"first_fragment"`
	}
	require.NoError(t, json.Unmarshal(b, &pin))
	require.Equal(t, "9edd064d304de711c3f159632a584253c446b0f9", pin.Producer)
	return pin.Call, pin.Snapshot, pin.FirstFragment
}

func TestProject_GroupedHistoryResolvesPinnedWholeMessage(t *testing.T) {
	old, snap, first := groupedPredecessor(t)
	whole := snap.Steering[0].Placement.Anchor.Identity
	require.NotEqual(t, first, whole, "the predecessor anchor commits to all four assistant parts, not the first fragment")
	for _, tc := range []struct {
		name          string
		removeResults bool
		interrupt     bool
		wantIndex     int
	}{
		{"contiguous_results", false, false, 8},
		{"pending_calls", true, false, 6},
		{"interrupted_results", false, true, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := aipapi.CloneCall(old)
			if tc.removeResults {
				call.Messages = append(call.Messages[:2], call.Messages[4:]...)
			}
			if tc.interrupt {
				call.Messages = append(call.Messages[:3], append([]aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("interrupt")}}}, call.Messages[3:]...)...)
			}
			items := adaptToOrderedItems(t, call)
			require.NotNil(t, items.Items[2].MessageEnvelope)
			fragment, err := cp.ItemIdentityOf(items.Items[2])
			require.NoError(t, err)
			require.Equal(t, first, fragment)
			out, ev, err := cp.Project(items, snap)
			require.NoError(t, err)
			require.Empty(t, ev.Fallbacks)
			require.Len(t, ev.Provenance, 1)
			require.Equal(t, tc.wantIndex, ev.Provenance[0].InjectedItemIndex)
			require.Equal(t, "Keep the original boundary.", out.Items[tc.wantIndex].Content[0].Text)
			without := append(out.Items[:tc.wantIndex:tc.wantIndex], out.Items[tc.wantIndex+1:]...)
			require.Equal(t, items.Items, without, "the whole expansion must remain ordered and unchanged")
			require.NoError(t, out.Validate())
			require.NoError(t, cp.VerifyAdaptationPreservesProjection(out, out, snap, ev.Provenance))
		})
	}
}

func TestProject_GroupedHistoryAdjacencyKeepsTheWholeAnswerMessage(t *testing.T) {
	old, snap, _ := groupedPredecessor(t)
	old.Messages[3].Parts[0].ToolCallID = "unrelated"
	old.Messages[2].Parts = append(old.Messages[2].Parts, old.Messages[3].Parts...)
	old.Messages = append(old.Messages[:3], old.Messages[4:]...)
	unrelated := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "unrelated", ToolName: "work", Content: []byte(`{}`)}}}
	old.Messages = append([]aipapi.Message{unrelated}, old.Messages...)
	_, legacyEvidence, err := cp.Project(old, snap)
	require.NoError(t, err)
	require.Equal(t, 4, *legacyEvidence.Provenance[0].InjectedLegacyIndex, "the existing policy follows the entire message when any result answers the anchor")
	out, ev, err := cp.Project(adaptToOrderedItems(t, old), snap)
	require.NoError(t, err)
	require.Equal(t, 9, ev.Provenance[0].InjectedItemIndex, "the unrelated result in the same original message must not be split away")
	require.NoError(t, out.Validate())
	require.NoError(t, cp.VerifyAdaptationPreservesProjection(out, out, snap, ev.Provenance))
}

func TestProject_GroupedHistoryFirstFragmentIsNotAnOriginalBoundary(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "standalone_after_group"}[standalone], func(t *testing.T) {
			old, snap, first := groupedPredecessor(t)
			snap.Steering[0].Placement.Anchor = &cp.MessageAnchor{Identity: first, Occurrence: 1}
			if standalone {
				old.Messages = append(old.Messages, aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("before")}})
			}
			out, ev, err := cp.Project(adaptToOrderedItems(t, old), snap)
			if !standalone {
				require.ErrorIs(t, err, cp.ErrAnchorNotFound, "a before-only message does not exist; its text fragment must not become an anchor")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 10, ev.Provenance[0].InjectedItemIndex, "the only original before-only message is after the complete mixed message, results and tail")
			require.NoError(t, out.Validate())
		})
	}
}

func TestProject_GroupedHistoryWithoutCorrespondenceStaysUnavailable(t *testing.T) {
	old, snap, _ := groupedPredecessor(t)
	for _, mode := range []string{"native", "partial", "inconsistent"} {
		t.Run(mode, func(t *testing.T) {
			call := adaptToOrderedItems(t, old)
			switch mode {
			case "native":
				for i := range call.Items {
					call.Items[i].MessageEnvelope = nil
				}
			case "partial":
				call.Items = append(call.Items[:4], call.Items[5:]...)
			case "inconsistent":
				call.Items[4].MessageEnvelope.GroupID = "different"
			}
			_, _, err := cp.Project(call, snap)
			require.Error(t, err, "no adjacency inference or partial-group match")
		})
	}
}
