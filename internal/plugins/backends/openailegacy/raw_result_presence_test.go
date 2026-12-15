package openailegacy_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Chat tool-message content is text: https://platform.openai.com/docs/api-reference/chat/create
// These fixtures pin the existing adapter's raw-result text rendering, not a raw-JSON wire.
func TestRawResultPresence_ChatRecordedTextPolicy(t *testing.T) {
	for _, tc := range []struct{ raw, text string }{
		{"", ""},
		{"{}", "{}"},
		{" [1] ", " [1] "},
		{"\"contents\"", "contents"},
		{"\"\"", ""},
		{" null ", ""},
		{"false", "false"},
		{" 1.20e+3 ", " 1.20e+3 "},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			var bodies [][]byte
			srv := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(body []byte) {
				bodies = append(bodies, append([]byte(nil), body...))
			}}))
			t.Cleanup(srv.Close)
			be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "sk-test"})
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ID: "m1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: string([]byte("{}"))}}, {Kind: aipapi.ItemKindToolResult, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: string([]byte(tc.raw)), RawOutput: true}}}}
			var inputs []aipapi.Call
			inputs = append(inputs, call)
			for _, spilled := range []bool{false, true} {
				source := aipapi.CloneCall(call)
				if spilled {
					blob, err := aipapi.NewContentBlob(spilledText(tc.raw))
					require.NoError(t, err)
					source.Items[1].ToolResult.Output, source.Items[1].ToolResult.OutputBlob, source.Items[1].ToolResult.RawOutput = "", blob, true
				}
				ordered, err := aipapi.AdaptCallForCandidate(source, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
				require.NoError(t, err)
				restored, err := aipapi.AdaptCallForCandidate(ordered, aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport))
				require.NoError(t, err)
				inputs = append(inputs, restored)
			}
			explicit := aipapi.CloneCall(call)
			explicit.Items[1].ToolResult.Output, explicit.Items[1].ToolResult.RawOutput = tc.text, false
			inputs = append(inputs, explicit)
			for _, input := range inputs {
				before := aipapi.CloneCall(input)
				stream, err := be.Open(t.Context(), input, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}})
				require.NoError(t, err)
				collected, err := aipapi.Collect(t.Context(), stream)
				require.NoError(t, err)
				require.Contains(t, collected.Text.String(), "stream-ok")
				require.Equal(t, before, input, "wire rendering must not alter canonical type")
			}
			require.Len(t, bodies, 4)
			for _, body := range bodies {
				require.Equal(t, bodies[0], body)
				var wire struct {
					Messages []struct{ Content json.RawMessage }
				}
				require.NoError(t, json.Unmarshal(body, &wire))
				var text string
				require.NoError(t, json.Unmarshal(wire.Messages[1].Content, &text))
				require.Equal(t, tc.text, text)
			}
		})
	}
}
