package openailegacy_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func strptr(s string) *string { return &s }

func TestMessageEnvelopeChatCandidateRecordedBody(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline only", true: "request and inline"}[explicit], func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(spilledText("before"))
			require.NoError(t, err)
			call := aipapi.Call{
				Items: []aipapi.Item{
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline"}}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}},
					{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "a", Name: "first", Arguments: "{}"}},
					{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "b", Name: "second", Arguments: "[]"}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "after"}}},
					{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "a", Output: "one"}},
					{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "b", Output: "two"}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same"}}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same"}}},
				},
			}
			aipapi.SetMessageEnvelopes(call.Items[0:1], aipapi.Message{Role: aipapi.RoleDeveloper, Name: strptr(""), Parts: []aipapi.Part{aipapi.TextPart("inline")}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[1:2], aipapi.Message{Role: aipapi.RoleUser, Name: strptr("user"), Parts: []aipapi.Part{aipapi.TextPart("question")}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[2:6], aipapi.Message{Role: aipapi.RoleAssistant, Name: strptr("agent"), Metadata: map[string]string{"proxy-private": "must-not-leak"}, Parts: []aipapi.Part{
				aipapi.TextPart("before"),
				{Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "first", Content: []byte("{}")},
				{Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "second", Content: []byte("[]")},
				aipapi.TextPart("after"),
			}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[6:7], aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "a", Text: "one"}}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[7:8], aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "b", Text: "two"}}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[8:9], aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("same")}}, aipapi.MessageOriginMessages)
			aipapi.SetMessageEnvelopes(call.Items[9:10], aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("same")}}, aipapi.MessageOriginMessages)
			if explicit {
				call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Name: new("guide"), Parts: []aipapi.Part{aipapi.TextPart("request")}}}
			}
			var bodies [][]byte
			srv := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(body []byte) {
				bodies = append(bodies, append([]byte(nil), body...))
			}}))
			t.Cleanup(srv.Close)
			be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "sk-test"})
			stream, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}})
			require.NoError(t, err)
			collected, err := aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			require.Contains(t, collected.Text.String(), "stream-ok")
			require.Len(t, bodies, 1)
			require.NotContains(t, string(bodies[0]), "must-not-leak")
			require.NotContains(t, string(bodies[0]), "message_envelope")
			var body struct {
				Messages []map[string]json.RawMessage `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(bodies[0], &body))
			offset := 0
			if explicit {
				offset = 1
			}
			require.Len(t, body.Messages, 7+offset)
			require.JSONEq(t, `""`, string(body.Messages[offset]["name"]))
			require.JSONEq(t, `"agent"`, string(body.Messages[2+offset]["name"]))
			require.JSONEq(t, `"beforeafter"`, string(body.Messages[2+offset]["content"]))
			var calls []json.RawMessage
			require.NoError(t, json.Unmarshal(body.Messages[2+offset]["tool_calls"], &calls))
			require.Len(t, calls, 2)
		})
	}
}

func TestMessageEnvelopeChatDecodedNames(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        *string
	}{
		{"absent", "", nil},
		{"null", `,"name":null`, nil},
		{"empty", `,"name":""`, new("")},
		{"named", `,"name":"participant"`, new("participant")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := frontend.DecodeChatRequest([]byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"question"`+tc.field+`}]}`), frontend.DecodeOptions{RouteSelector: "openai:gpt-4o-mini"})
			require.NoError(t, err)
			require.Equal(t, tc.want, decoded.Call.Items[0].MessageEnvelope.Name)
			p, err := backend.ParamsForCall(decoded.Call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}})
			require.NoError(t, err)
			wire, err := json.Marshal(p.Messages[0])
			require.NoError(t, err)
			if tc.want == nil {
				require.False(t, strings.Contains(string(wire), `"name"`))
			} else {
				var message map[string]any
				require.NoError(t, json.Unmarshal(wire, &message))
				require.Equal(t, *tc.want, message["name"])
			}
		})
	}
}
