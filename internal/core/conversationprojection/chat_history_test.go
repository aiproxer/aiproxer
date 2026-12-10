package conversationprojection_test

import (
	"testing"

	cp "github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestChatUnavailableCorrelationDoesNotInventAnchor(t *testing.T) {
	d, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":"before","tool_calls":[{"id":"a","type":"function","function":{"name":"work","arguments":"{}"}}]},{"role":"assistant","content":"before","tool_calls":[{"id":"a","type":"function","function":{"name":"work","arguments":"{}"}}]}]}`), frontend.DecodeOptions{RouteSelector: "stub:m"})
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	require.False(t, d.DirectiveSourceMappingComplete)
	identity, err := cp.MessageIdentityOf(aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "work", Content: []byte("{}")}}})
	require.NoError(t, err)
	snapshot := cp.Snapshot{Steering: []cp.Overlay{{OverlayID: "steer", Revision: 1, SlotOrdinal: 1, Active: true, Message: cp.OverlayMessage{Role: aipapi.RoleSystem, Text: "after"}, Placement: cp.Placement{Kind: cp.PlacementAfterMessage, Anchor: &cp.MessageAnchor{Identity: identity, Occurrence: 2}}, AnchorMissingPolicy: cp.AnchorFailClosed}}}
	_, _, err = cp.Project(*d.Call, snapshot)
	require.ErrorIs(t, err, cp.ErrAnchorNotFound, "the repeated call group has unavailable correlation, not a second stable message anchor")
	snapshot.Steering[0].Placement.Anchor.Occurrence = 1
	_, _, err = cp.Project(*d.Call, snapshot)
	require.NoError(t, err, "the ordinary preceding call remains anchorable")
}
