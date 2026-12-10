package backend_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	chat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	anthropic "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	chatfront "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	responsesfront "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/refbackend"
	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	refchat "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls
// "Example of empty tool result": content is optional; results precede user text.
// Null is existing adapter compatibility input, not a vendor-wire certification.
// These bodies pin existing normalization, not original ingress JSON spelling.
func TestAnthropicEmptyResults_CandidateRecordedBodies(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		mixed               bool
	}{
		{name: "empty string", content: `,"content":""`},
		{name: "null", content: `,"content":null`},
		{name: "empty array", content: `,"content":[]`},
		{name: "missing"},
		{name: "text parts", content: `,"content":[{"type":"text","text":" first\n"},{"type":"text","text":"second " }]`, want: " first\nsecond "},
		{name: "mixed results and user text", content: `,"content":""`, mixed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := `{"type":"tool_use","id":"c","name":"work","input":{}}`
			results := `{"type":"tool_result","tool_use_id":"c"` + tc.content + `}`
			if tc.mixed {
				calls += `,{"type":"tool_use","id":"d","name":"work","input":{}}`
				results += `,{"type":"tool_result","tool_use_id":"d","content":"second"},{"type":"text","text":"continue"}`
			}
			decoded, err := front.DecodeMessageRequest([]byte(`{"model":"fixture","max_tokens":64,"messages":[{"role":"user","content":"check"},{"role":"assistant","content":[`+calls+`]},{"role":"user","content":[`+results+`]}]}`), front.DecodeOptions{RouteSelector: "backend:fixture"})
			require.NoError(t, err)
			require.NoError(t, decoded.Call.Validate())
			before := aipapi.CloneCall(*decoded.Call)
			target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
			require.NoError(t, aipapi.CheckProjectionFeasibility(*decoded.Call, target))
			ordered, err := aipapi.AdaptCallForCandidate(*decoded.Call, target)
			require.NoError(t, err)
			require.NoError(t, ordered.Validate())
			resultIndex := 2
			if tc.mixed {
				resultIndex = 3
			}
			require.Equal(t, aipapi.ItemKindToolResult, ordered.Items[resultIndex].Kind)
			require.Equal(t, &aipapi.ToolResultItem{CallID: "c", Output: tc.want}, ordered.Items[resultIndex].ToolResult)

			for _, protocol := range []string{"Anthropic", "Chat"} {
				t.Run(protocol, func(t *testing.T) {
					var be execbackend.Backend
					var requests func() []refbackend.Request
					if protocol == "Anthropic" {
						handler := refanthropic.NewHandler(refanthropic.Config{})
						server := httptest.NewServer(handler)
						t.Cleanup(server.Close)
						be = anthropic.NewBackend(anthropic.Config{BaseURL: server.URL, APIKey: "fixture"})
						requests = handler.Requests
					} else {
						handler := refchat.NewHandler(refchat.Config{})
						server := httptest.NewServer(handler)
						t.Cleanup(server.Close)
						be = chat.New(chat.Config{BaseURL: server.URL + "/v1", APIKey: "fixture"})
						requests = handler.Requests
					}
					restored, err := aipapi.AdaptCallForCandidate(ordered, aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport))
					require.NoError(t, err)
					require.NoError(t, restored.Validate())
					if restored.HasItemAuthority() {
						require.Equal(t, ordered.Items, restored.Items)
					} else {
						require.Equal(t, legacyAnthropicCall(t, &before).Messages, restored.Messages)
					}
					for _, call := range []aipapi.Call{*decoded.Call, restored} {
						adapted, err := aipapi.AdaptCallForCandidate(call, aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport))
						require.NoError(t, err)
						stream, err := be.Open(t.Context(), adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}})
						require.NoError(t, err)
						collected, err := aipapi.Collect(t.Context(), stream)
						require.NoError(t, err)
						require.True(t, collected.FinishReceived)
						require.Nil(t, collected.TerminalError)
					}
					recorded := requests()
					require.Len(t, recorded, 2)
					require.Equal(t, recorded[0].Body, recorded[1].Body, "candidate conversion must preserve actual SDK request bytes")
					var wire struct {
						Messages []struct {
							Role       string
							ToolCallID string `json:"tool_call_id"`
							Content    json.RawMessage
						}
					}
					require.NoError(t, json.Unmarshal(recorded[1].Body, &wire))
					if protocol == "Chat" {
						require.Equal(t, "tool", wire.Messages[2].Role)
						require.Equal(t, "c", wire.Messages[2].ToolCallID)
						var text string
						require.NoError(t, json.Unmarshal(wire.Messages[2].Content, &text))
						require.Equal(t, tc.want, text)
					} else {
						require.Equal(t, "user", wire.Messages[2].Role)
						var blocks []map[string]json.RawMessage
						require.NoError(t, json.Unmarshal(wire.Messages[2].Content, &blocks))
						require.JSONEq(t, `"c"`, string(blocks[0]["tool_use_id"]))
						if tc.want == "" {
							require.NotContains(t, blocks[0], "content", "empty result must not fabricate a text block")
						}
					}
				})
			}
			require.Equal(t, before, *decoded.Call)
		})
	}
}

func TestEmptyResultProducers_ExistingAdmission(t *testing.T) {
	for _, content := range []string{`""`, `null`, ""} {
		field := ""
		if content != "" {
			field = `,"content":` + content
		}
		_, err := chatfront.DecodeChatRequest([]byte(`{"model":"fixture","messages":[{"role":"tool","tool_call_id":"c"`+field+`}]}`), chatfront.DecodeOptions{RouteSelector: "backend:fixture"})
		require.ErrorContains(t, err, "tool message content is required")
		output := ""
		if content != "" {
			output = `,"output":` + content
		}
		decoded, err := responsesfront.DecodeCreateRequest([]byte(`{"model":"fixture","input":[{"type":"function_call","call_id":"c","name":"work","arguments":"{}"},{"type":"function_call_output","call_id":"c"`+output+`}]}`), responsesfront.DecodeOptions{RouteSelector: "backend:fixture"})
		if content != `""` {
			require.ErrorContains(t, err, "function_call_output requires output")
			continue
		}
		require.NoError(t, err)
		require.NoError(t, decoded.Call.Validate())
		require.Equal(t, &aipapi.ToolResultItem{CallID: "c"}, decoded.Call.Items[1].ToolResult)
	}
}
