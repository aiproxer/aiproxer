package backend_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	chat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	responses "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	anthropic "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAnthropicToolResults_Replay(t *testing.T) {
	t.Parallel()

	decoded, err := front.DecodeMessageRequest([]byte(`{
		"model":"fixture","max_tokens":64,"messages":[
			{"role":"user","content":"Check both cities."},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call_paris","name":"get_weather","input":{"city":"Paris"}},
				{"type":"tool_use","id":"call_rome","name":"get_weather","input":{"city":"Rome"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call_paris","content":"{\"celsius\":18}"},
				{"type":"tool_result","tool_use_id":"call_rome","content":[{"type":"text","text":" 21 degrees\n"}]},
				{"type":"text","text":"Give a comparison."},
				{"type":"text","text":"Use Celsius."}
			]}
		]
	}`), front.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}

	t.Run("Chat", func(t *testing.T) {
		params, err := chat.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		raw, err := json.Marshal(params.Messages)
		require.NoError(t, err)
		assert.JSONEq(t, `[
			{"role":"user","content":"Check both cities."},
			{"role":"assistant","content":null,"tool_calls":[
				{"type":"function","id":"call_paris","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
				{"type":"function","id":"call_rome","function":{"name":"get_weather","arguments":"{\"city\":\"Rome\"}"}}
			]},
			{"role":"tool","tool_call_id":"call_paris","content":"{\"celsius\":18}"},
			{"role":"tool","tool_call_id":"call_rome","content":" 21 degrees\n"},
			{"role":"user","content":[{"type":"text","text":"Give a comparison."},{"type":"text","text":"Use Celsius."}]}
		]`, string(raw))
	})

	t.Run("Responses", func(t *testing.T) {
		params, err := responses.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		raw, err := json.Marshal(params.Input.OfInputItemList)
		require.NoError(t, err)
		assert.JSONEq(t, `[
			{"role":"user","content":"Check both cities."},
			{"type":"function_call","call_id":"call_paris","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},
			{"type":"function_call","call_id":"call_rome","name":"get_weather","arguments":"{\"city\":\"Rome\"}"},
			{"type":"function_call_output","call_id":"call_paris","output":"{\"celsius\":18}"},
			{"type":"function_call_output","call_id":"call_rome","output":" 21 degrees\n"},
			{"role":"user","content":[{"type":"input_text","text":"Give a comparison."},{"type":"input_text","text":"Use Celsius."}]}
		]`, string(raw))
	})

	t.Run("Native Anthropic", func(t *testing.T) {
		params, err := anthropic.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		raw, err := json.Marshal(params.Messages)
		require.NoError(t, err)
		assert.JSONEq(t, `[
			{"role":"user","content":[{"type":"text","text":"Check both cities."}]},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call_paris","name":"get_weather","input":{"city":"Paris"}},
				{"type":"tool_use","id":"call_rome","name":"get_weather","input":{"city":"Rome"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call_paris","is_error":false,"content":[{"type":"text","text":"{\"celsius\":18}"}]},
				{"type":"tool_result","tool_use_id":"call_rome","is_error":false,"content":[{"type":"text","text":" 21 degrees\n"}]},
				{"type":"text","text":"Give a comparison."},
				{"type":"text","text":"Use Celsius."}
			]}
		]`, string(raw))
	})

	t.Run("Results only", func(t *testing.T) {
		call := aipapi.CloneCall(*decoded.Call)
		call.Items = call.Items[:len(call.Items)-1]
		for i := len(call.Items) - 2; i < len(call.Items); i++ {
			call.Items[i].MessageEnvelope.Count--
		}

		chatParams, err := chat.ParamsForCall(&call, cand)
		require.NoError(t, err)
		require.Len(t, chatParams.Messages, 4)

		responseParams, err := responses.ParamsForCall(&call, cand)
		require.NoError(t, err)
		require.Len(t, responseParams.Input.OfInputItemList, 5)
	})

	t.Run("Misplaced result", func(t *testing.T) {
		call := aipapi.CloneCall(*decoded.Call)
		call.Items[4], call.Items[5] = call.Items[5], call.Items[4]
		call.Items[4].MessageEnvelope.Index, call.Items[5].MessageEnvelope.Index = 1, 2
		_, err := chat.ParamsForCall(&call, cand)
		require.ErrorContains(t, err, `unsupported part kind "tool_result"`)
		_, err = responses.ParamsForCall(&call, cand)
		require.ErrorContains(t, err, `unsupported part kind "tool_result"`)
	})
}
