package openairesponses_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func legacyResponseCall(t *testing.T, call *aipapi.Call) *aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{
		Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1},
	})
	view, err := aipapi.ProjectItemsToLegacyView(*call, target)
	require.NoError(t, err)
	out := *call
	out.Items, out.Instructions, out.Messages = nil, view.Instructions, view.Messages
	return &out
}

func TestResponsesRepresentableHistoryPreservesPrefixAndOrder(t *testing.T) {
	const body = `{"model":"gpt-6.2-sol","instructions":"turn guidance","input":[
		{"role":"system","content":"reusable guidance"},
		{"role":"user","content":"first turn"},
		{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-a"},
		{"role":"assistant","content":"  I'll check.\n"},
		{"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":null},
		{"type":"function_call","call_id":"call_MiXeD_42","name":"lookup","arguments":"{ \"q\": 1 }"},
		{"type":"function_call_output","call_id":"call_MiXeD_42","output":" { \"found\" : true }\n"},
		{"type":"reasoning","id":"rs_3","summary":[]},
		{"role":"assistant","content":"Done.  "},
		{"role":"user","content":"next turn"}
	]}`
	decoded, err := frontend.DecodeCreateRequest([]byte(body), frontend.DecodeOptions{RouteSelector: "fixture:gpt-6.2-sol"})
	require.NoError(t, err)
	params, err := openairesponses.ParamsForCall(legacyResponseCall(t, decoded.Call), routing.AttemptCandidate{})
	require.NoError(t, err)
	wire, err := json.Marshal(params)
	require.NoError(t, err)
	var final struct {
		Instructions string
		Input        []map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal(wire, &final))
	require.Equal(t, "turn guidance", final.Instructions)

	want := []map[string]string{
		{"role": `"system"`, "content": `"reusable guidance"`},
		{"role": `"user"`, "content": `"first turn"`},
		{"type": `"reasoning"`, "id": `"rs_1"`, "encrypted_content": `"opaque-a"`},
		{"role": `"assistant"`, "content": `"  I'll check.\n"`},
		{"type": `"reasoning"`, "id": `"rs_2"`, "encrypted_content": `null`},
		{"type": `"function_call"`, "call_id": `"call_MiXeD_42"`, "arguments": `"{ \"q\": 1 }"`},
		{"type": `"function_call_output"`, "call_id": `"call_MiXeD_42"`, "output": `" { \"found\" : true }\n"`},
		{"type": `"reasoning"`, "id": `"rs_3"`},
		{"role": `"assistant"`, "content": `"Done.  "`},
		{"role": `"user"`, "content": `"next turn"`},
	}
	require.Len(t, final.Input, len(want))
	for i, item := range want {
		for field, value := range item {
			require.JSONEq(t, value, string(final.Input[i][field]), "input[%d].%s", i, field)
		}
	}
	require.NotContains(t, final.Input[7], "encrypted_content")
}
