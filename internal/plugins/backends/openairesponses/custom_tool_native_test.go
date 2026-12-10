package openairesponses_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3/responses"
	"github.com/stretchr/testify/require"
)

// Oracle: https://developers.openai.com/api/reference/resources/responses/methods/create
// Create a model response, Custom tools and CustomToolCall / CustomToolCallOutput input items.
func TestCustomToolNativeRequestReplaysWireShape(t *testing.T) {
	t.Parallel()
	const tools = `[
		{"type":"custom","name":"rewrite","description":"Rewrite an example","format":{"type":"grammar","syntax":"lark","definition":"start: \"hello\""}},
		{"type":"custom","name":"echo","format":{"type":"text"}}
	]`
	const input = `[
		{"type":"custom_tool_call","id":"ctc_provider","call_id":"call_client","name":"rewrite","input":"hello\nworld"},
		{"type":"custom_tool_call_output","id":"cto_client","call_id":"call_client","output":"\"ready\""}
	]`
	d, err := frontend.DecodeCreateRequest([]byte(`{"model":"gpt-5","tools":`+tools+`,"input":`+input+`}`), frontend.DecodeOptions{
		RouteSelector: "openai-responses:gpt-5",
	})
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-5"}}
	params, err := backend.ParamsForCall(legacyResponseCall(t, d.Call), cand)
	require.NoError(t, err)
	wire, err := json.Marshal(params)
	require.NoError(t, err)
	var got struct {
		Tools json.RawMessage
		Input json.RawMessage
	}
	require.NoError(t, json.Unmarshal(wire, &got))
	require.JSONEq(t, tools, string(got.Tools))
	require.JSONEq(t, input, string(got.Input))
}

// Oracle: https://developers.openai.com/api/reference/resources/responses/methods/create
// Create a model response, output items (OutputMessage and CustomToolCall).
func TestCustomToolNativeCompletionPreservesOrderAndIdentity(t *testing.T) {
	t.Parallel()
	const custom = `{"type":"custom_tool_call","id":"ctc_provider","call_id":"call_distinct","name":"rewrite","input":"hello\nworld","status":"completed"}`
	var response responses.Response
	require.NoError(t, json.Unmarshal([]byte(`{"status":"completed","output":[
		{"type":"message","id":"msg_before","role":"assistant","content":[{"type":"output_text","text":"before","annotations":[]}],"status":"completed"},
		`+custom+`,
		{"type":"message","id":"msg_after","role":"assistant","content":[{"type":"output_text","text":"after","annotations":[]}],"status":"completed"}
	]}`), &response))
	events, err := backend.CompletionEvents(response)
	require.NoError(t, err)
	wire := httptest.NewRecorder()
	require.NoError(t, frontend.WriteNonStreamJSON(t.Context(), wire, &aipapi.Call{}, aipapi.NewFixedEventStream(events), frontend.EncodeOptions{}))
	var got struct {
		Output []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(wire.Body.Bytes(), &got))
	require.Len(t, got.Output, 3)
	require.Contains(t, string(got.Output[0]), `"text":"before"`)
	require.JSONEq(t, custom, string(got.Output[1]))
	require.Contains(t, string(got.Output[2]), `"text":"after"`)
}
