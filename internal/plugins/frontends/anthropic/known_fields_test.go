package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/testkit/knownfields"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// The fixture checks decoding of the 2023-06-01 request fields. Sampling
// and structured output support vary by model. Reserved metadata keys
// exercise the AIProxer policy in #2224.
// https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01
func TestKnownRequestFields(t *testing.T) {
	t.Parallel()

	var handler Handler
	decoded, err := handler.spec().Decode(frontendpipe.DecodeContext{
		Ctx: t.Context(), RouteSelector: "guard:fixture",
		Body: []byte(`{
			"model":"fixture","MODEL":{"fixture_only":true},"stream":true,"max_tokens":72,
			"messages":[{"role":"user","content":"anthropic field guard"}],
			"system":"anthropic guard instructions",
			"temperature":0.45,"top_p":0.7,"top_k":40,
			"thinking":{"type":"disabled"},"stop_sequences":["DONE"],
			"tools":[{"name":"lookup","description":"look up the city",
				"input_schema":{"type":"object","properties":{"city":{"type":"string"}}}
			}],
			"tool_choice":{"type":"tool","name":"lookup"},
			"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false}}},
			"cache_control":{"type":"ephemeral","ttl":"1h"},
			"metadata":{"aip_session_id":"anthropic-field-session","user_id":"anthropic-field-guard","aip_resume_token":"fixture-only-token"}
		}`),
	})
	require.NoError(t, err)

	call := decoded.Call
	require.Len(t, call.Items, 1)
	require.True(t, call.HasItemAuthority())
	tools := aipapi.CloneCall(*call).Tools
	for i := range tools {
		tools[i].OriginalDeclaration = nil
	}
	require.Empty(t, call.Session.AuthoritativeSessionID)
	require.Empty(t, call.Session.ResumeToken)
	ttl, present, err := call.AutomaticCacheControl()
	require.NoError(t, err)
	require.True(t, present)
	temperature, topP, maxTokens, topK := 0.45, 0.7, 72, int64(40)
	type outputControl struct {
		Effort string
		Format string
	}
	fields := map[string]knownfields.Observation{
		"model":       {Got: string(call.Extensions[extModelJSONKey]), Want: `"fixture"`},
		"stream":      {Got: call.Invocation.DeliveryMode, Want: aipapi.DeliveryModeStreaming},
		"max_tokens":  {Got: call.Options.MaxOutputTokens, Want: &maxTokens},
		"messages":    {Got: call.Items[0].Content, Want: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "anthropic field guard"}}},
		"system":      {Got: call.Instructions, Want: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("anthropic guard instructions")}}}},
		"temperature": {Got: call.Options.Temperature, Want: &temperature},
		"top_p":       {Got: call.Options.TopP, Want: &topP},
		"tools": {Got: tools, Want: []aipapi.ToolDef{{
			Name: "lookup", Description: "look up the city",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}}},
		"tool_choice":   {Got: call.ToolChoice, Want: aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: "lookup"}},
		"cache_control": {Got: ttl, Want: aipapi.AutomaticCacheTTL1h},
		"metadata":      {Got: string(call.Extensions[appmetadata.Anthropic]), Want: `{"user_id":"anthropic-field-guard"}`},
		"output_config": {
			Got: outputControl{
				Effort: call.Options.ReasoningEffort,
				Format: string(call.Extensions[capabilityfacts.AnthropicOutputFormat]),
			},
			Want: outputControl{Effort: "high", Format: `{"type":"json_schema","schema":{"type":"object","additionalProperties":false}}`},
		},
		"top_k":          {Got: call.Options.TopK, Want: &topK},
		"stop_sequences": {Got: call.Options.StopSequences, Want: []string{"DONE"}},
		"thinking":       {Got: call.Options.Thinking, Want: &aipapi.ThinkingControl{Mode: aipapi.ThinkingDisabled}},
	}

	knownfields.Check(t, knownfields.Anthropic(), fields)
}
