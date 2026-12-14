package openairesponses

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/internal/testkit/knownfields"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// The fixture checks decoding before model admission and continuation lookup.
// The instructions include the JSON mode precondition.
// https://developers.openai.com/api/reference/resources/responses/methods/create
// https://developers.openai.com/api/docs/guides/structured-outputs#json-mode
func TestKnownRequestFields(t *testing.T) {
	t.Parallel()

	decoded, err := DecodeCreateRequest([]byte(`{
		"model":"fixture","MODEL":{"fixture_only":true},"stream":true,"input":"responses field guard",
		"instructions":"Return a JSON object for the response guard.",
		"tools":[{"type":"function","name":"lookup","description":"look up the city",
			"parameters":{"type":"object","properties":{"city":{"type":"string"}}}
		}],
		"tool_choice":"required","parallel_tool_calls":false,
		"temperature":0.4,"top_p":0.67,"max_output_tokens":83,
		"text":{"verbosity":"high","format":{"type":"json_object"}},
		"previous_response_id":"resp_guard_parent","store":false,"truncation":"auto",
		"prompt_cache_key":"responses-field-guard",
		"metadata":{"aip_session_id":"responses-field-session","application":"responses-field-guard","aip_resume_token":"fixture-only-token"}
	}`), DecodeOptions{RouteSelector: "guard:fixture", AllowContinuation: true})
	require.NoError(t, err)
	_, backgroundErr := DecodeCreateRequest([]byte(`{"model":"fixture","input":"hello","background":true}`), DecodeOptions{RouteSelector: "guard:fixture"})

	call := decoded.Call
	tools := aipapi.CloneCall(*call).Tools
	for i := range tools {
		tools[i].OriginalDeclaration = nil
	}
	require.Empty(t, call.Session.AuthoritativeSessionID)
	require.Empty(t, call.Session.ResumeToken)
	temperature, topP, maxTokens, parallel := 0.4, 0.67, 83, false
	type textControls struct {
		Verbosity aipapi.VerbosityLevel
		Residual  string
	}
	fields := map[string]knownfields.Observation{
		"model":        {Got: string(call.Extensions[extModelJSONKey]), Want: `"fixture"`},
		"stream":       {Got: call.Invocation.DeliveryMode, Want: aipapi.DeliveryModeStreaming},
		"background":   {Got: backgroundErr, Want: unsupportedControlError("background execution mode is unsupported")},
		"input":        {Got: call.Items, Want: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "responses field guard"}}}}},
		"instructions": {Got: call.Instructions, Want: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("Return a JSON object for the response guard.")}}}},
		"tools": {Got: tools, Want: []aipapi.ToolDef{{
			Name: "lookup", Description: "look up the city",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}}},
		"tool_choice":          {Got: call.ToolChoice, Want: aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}},
		"parallel_tool_calls":  {Got: call.Options.ParallelToolCalls, Want: &parallel},
		"temperature":          {Got: call.Options.Temperature, Want: &temperature},
		"top_p":                {Got: call.Options.TopP, Want: &topP},
		"max_output_tokens":    {Got: call.Options.MaxOutputTokens, Want: &maxTokens},
		"metadata":             {Got: string(call.Extensions[appmetadata.Responses]), Want: `{"application":"responses-field-guard"}`},
		"prompt_cache_key":     {Got: call.PromptCacheKey, Want: "responses-field-guard"},
		"previous_response_id": {Got: decoded.previousResponseID, Want: "resp_guard_parent"},
		"store":                {Got: string(call.Extensions[openaicontrols.BestEffortResponsesStore]), Want: "false"},
		"truncation":           {Got: string(call.Extensions[openaicontrols.ResponsesTruncation]), Want: `"auto"`},
		"text": {
			Got:  textControls{call.Options.Verbosity, string(call.Extensions[openrouterwire.ExtraBodyExtPrefix+"text"])},
			Want: textControls{aipapi.VerbosityHigh, `{"format":{"type":"json_object"}}`},
		},
	}
	catalog := knownfields.Responses()
	knownfields.CheckInventory(t, slices.Collect(maps.Keys(responsesKnownBodyKeys)), catalog)
	knownfields.Check(t, catalog, fields)
}
