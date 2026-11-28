package openailegacy

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/internal/testkit/knownfields"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// The fixture checks decoding of individual documented fields. Model support
// for their combination is evaluated during admission. Reserved metadata
// keys exercise the AIProxer policy in #2224.
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
func TestKnownRequestFields(t *testing.T) {
	t.Parallel()

	opts := DecodeOptions{RouteSelector: "guard:fixture"}
	decoded, err := DecodeChatRequest([]byte(`{
		"model":"fixture","MODEL":{"fixture_only":true},"stream":true,"stream_options":{"include_usage":true},
		"messages":[{"role":"user","content":"chat field guard"}],
		"tools":[{"type":"function","function":{
			"name":"lookup","description":"look up the city",
			"parameters":{"type":"object","properties":{"city":{"type":"string"}}}
		}}],
		"tool_choice":"required","parallel_tool_calls":false,
		"temperature":0.3,"top_p":0.75,"max_tokens":65,"reasoning_effort":"high","verbosity":"low",
		"stop":["END"],"presence_penalty":0,"frequency_penalty":-0.5,"logit_bias":{},"seed":0,
		"logprobs":true,"top_logprobs":7,
		"prompt_cache_key":"chat-field-guard",
		"metadata":{"aip_session_id":"chat-field-session","application":"chat-field-guard","aip_resume_token":"fixture-only-token"}
	}`), opts)
	require.NoError(t, err)
	alias, err := DecodeChatRequest([]byte(`{
		"model":"fixture","messages":[{"role":"user","content":"alias probe"}],"max_completion_tokens":91
	}`), opts)
	require.NoError(t, err)

	singleChoice := opts
	singleChoice.singleChoiceOnly = true
	_, multipleChoiceErr := DecodeChatRequest([]byte(`{
		"model":"fixture","messages":[{"role":"user","content":"choice probe"}],"n":2
	}`), singleChoice)

	legacyInsertion, err := DecodeChatRequest([]byte(`{
		"model":"fixture","messages":[{"role":"user","content":"suffix policy probe"}],"suffix":""
	}`), opts)
	require.NoError(t, err)

	call := decoded.Call
	require.Empty(t, call.Session.AuthoritativeSessionID)
	require.Empty(t, call.Session.ResumeToken)
	temperature, topP := 0.3, 0.75
	maxTokens, maxCompletionTokens, parallel := 65, 91, false
	fields := map[string]knownfields.Observation{
		"model":    {Got: string(call.Extensions[extModelJSONKey]), Want: `"fixture"`},
		"stream":   {Got: call.Invocation.DeliveryMode, Want: aipapi.DeliveryModeStreaming},
		"messages": {Got: call.Messages, Want: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("chat field guard")}}}},
		"tools": {Got: call.Tools, Want: []aipapi.ToolDef{{
			Name: "lookup", Description: "look up the city",
			Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}}},
		"tool_choice":           {Got: call.ToolChoice, Want: aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}},
		"temperature":           {Got: call.Options.Temperature, Want: &temperature},
		"top_p":                 {Got: call.Options.TopP, Want: &topP},
		"max_tokens":            {Got: call.Options.MaxOutputTokens, Want: &maxTokens},
		"max_completion_tokens": {Got: alias.Call.Options.MaxOutputTokens, Want: &maxCompletionTokens},
		"parallel_tool_calls":   {Got: call.Options.ParallelToolCalls, Want: &parallel},
		"reasoning_effort":      {Got: call.Options.ReasoningEffort, Want: "high"},
		"verbosity":             {Got: call.Options.Verbosity, Want: aipapi.VerbosityLow},
		"stream_options":        {Got: string(call.Extensions[extStreamOptsJSONKey]), Want: `{"include_usage":true}`},
		"prompt_cache_key":      {Got: call.PromptCacheKey, Want: "chat-field-guard"},
		"logprobs":              {Got: string(call.Extensions[openaicontrols.Logprobs]), Want: "true"},
		"top_logprobs":          {Got: string(call.Extensions[openaicontrols.TopLogprobs]), Want: "true"},
		"metadata":              {Got: string(call.Extensions[appmetadata.ChatCompletions]), Want: `{"application":"chat-field-guard"}`},
		"n":                     {Got: errors.Is(multipleChoiceErr, errMultipleChoices), Want: true},
		"stop":                  {Got: call.Options.StopSequences, Want: []string{"END"}},
		"presence_penalty":      {Got: call.Options.PresencePenalty, Want: new(float64(0))},
		"frequency_penalty":     {Got: call.Options.FrequencyPenalty, Want: new(-0.5)},
		"logit_bias":            {Got: call.Options.LogitBias, Want: new(map[string]int64{})},
		"seed":                  {Got: call.Options.Seed, Want: new(int64(0))},
		// Legacy insertion controls are carried for compatibility admission.
		"suffix": {Got: legacyInsertion.Call.Options.Suffix, Want: new("")},
	}
	catalog := knownfields.Chat()
	knownfields.CheckInventory(t, slices.Collect(maps.Keys(legacyKnownBodyKeys)), catalog)
	knownfields.Check(t, catalog, fields)
}

func TestChatRequestControlsRejectNullMembers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		field string
		json  string
	}{
		{field: "stop", json: `["END",null]`},
		{field: "logit_bias", json: `{"123":null}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			body := `{"model":"fixture","messages":[{"role":"user","content":"test"}],"` + tc.field + `":` + tc.json + `}`
			_, err := DecodeChatRequest([]byte(body), DecodeOptions{RouteSelector: "guard:fixture"})
			require.ErrorContains(t, err, tc.field)
		})
	}
}
