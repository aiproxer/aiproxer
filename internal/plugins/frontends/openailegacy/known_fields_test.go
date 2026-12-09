package openailegacy

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"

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
func capturedEnvelopeFixture(t testing.TB, messages []string, matched int, before, after string) ([]byte, DecodeOptions, prefixreuse.VerifiedPrefix) {
	t.Helper()
	var body strings.Builder
	body.WriteString("{" + before + `"messages":`)
	start := body.Len()
	body.WriteByte('[')
	spans := make([]jsonshape.Span, len(messages))
	for i, message := range messages {
		if i > 0 {
			body.WriteByte(',')
		}
		spans[i] = jsonshape.Span{Offset: int64(body.Len()), Length: int64(len(message))}
		body.WriteString(message)
	}
	body.WriteByte(']')
	end := body.Len()
	body.WriteString(after + "}")
	raw := []byte(body.String())
	if !json.Valid(raw) {
		t.Fatal("fixture is not complete original JSON")
	}
	seed := []byte(`{"model":"fixture","messages":` + string(raw[start:end]) + "}")
	opts := DecodeOptions{RouteSelector: "stub:fixture"}
	_, items, err := decodeChatRequest(seed, opts, &prefixreuse.VerifiedPrefix{}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	opts.historySpan = jsonshape.Span{Offset: int64(start), Length: int64(end - start)}
	opts.historyItems = spans
	return raw, opts, prefixreuse.VerifiedPrefix{Present: true, SourceCount: len(messages), RetainedSourceCount: matched, Items: items[:matched]}
}

func largeEnvelopeMessages() []string {
	messages := make([]string, 129)
	for i := range 128 {
		messages[i] = `{"role":"user","content":"` + strings.Repeat("x", 4096) + `"}`
	}
	messages[128] = `{"role":"user","content":"current suffix"}`
	return messages
}

func TestCapturedEnvelope_DoesNotRematerializeVerifiedMessages(t *testing.T) {
	body, opts, prefix := capturedEnvelopeFixture(t, largeEnvelopeMessages(), 128, `"model":"fixture",`, `,"temperature":0.25,"stream":true`)
	original := string(body)
	allocs := testing.AllocsPerRun(10, func() {
		decoded, items, err := decodeChatRequest(body, opts, &prefix, func() bool { return true })
		if err != nil || len(items) != 129 || decoded == nil || len(decoded.Call.Messages) != 129 || decoded.Call.Messages[128].Parts[0].Text != "current suffix" {
			t.Fatalf("resumed decode failed: %v", err)
		}
	})
	if allocs >= float64(len(prefix.Items)) {
		t.Fatalf("verified history still materialized per item: %g allocations for %d verified items", allocs, len(prefix.Items))
	}
	if string(body) != original {
		t.Fatal("original request mutated by envelope projection")
	}
}

func TestCapturedEnvelope_ControlsErrorsAndSourceCoverageMatchFullDecode(t *testing.T) {
	messages := []string{
		`{"role":"user","content":"` + strings.Repeat("x", 2048) + `"}`,
		`{"role":"assistant","content":""}`,
		`{"role":"tool","tool_call_id":"","content":"omitted"}`,
		`{"role":"user","content":"suffix"}`,
	}
	for _, tc := range []struct{ name, before, after string }{
		{"model-last", "", `,"temperature":0.5,"model":"fixture","stream":true`},
		{"controls", `"model":"fixture","metadata":{"application":"current"},`, `,"max_tokens":12,"stop":["END"],"seed":0,"tools":[{"type":"function","function":{"name":"lookup","parameters":{}}}]`},
		{"typed-before", `"stream":123,"model":"fixture",`, `,"temperature":false`},
		{"typed-after", `"model":"fixture",`, `,"stream":123,"temperature":false`},
		{"conflicting-caps", `"model":"fixture","max_tokens":1,`, `,"max_completion_tokens":2`},
		{"bad-stop", `"model":"fixture",`, `,"stop":[null]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, opts, prefix := capturedEnvelopeFixture(t, messages, 3, tc.before, tc.after)
			fullOpts := opts
			fullOpts.historySpan, fullOpts.historyItems = jsonshape.Span{}, nil
			want, wantItems, wantErr := decodeChatRequest(body, fullOpts, &prefix, func() bool { return true })
			got, gotItems, gotErr := decodeChatRequest(body, opts, &prefix, func() bool { return true })
			require.Equal(t, wantErr, gotErr)
			require.Equal(t, want, got)
			require.Equal(t, wantItems, gotItems)
		})
	}
}

func TestCapturedEnvelope_UntrustedLayoutsAndControlDominanceFallBack(t *testing.T) {
	body, originalOpts, originalPrefix := capturedEnvelopeFixture(t, largeEnvelopeMessages(), 128, `"model":"fixture",`, `,"stream":true`)
	for _, reason := range []string{"no-receipt", "negative", "out-of-bounds", "overlap", "outside-array", "count", "empty-prefix", "absent-prefix"} {
		t.Run(reason, func(t *testing.T) {
			opts, prefix := originalOpts, originalPrefix
			opts.historyItems = slices.Clone(opts.historyItems)
			switch reason {
			case "no-receipt":
				opts.historySpan = jsonshape.Span{}
			case "negative":
				opts.historySpan.Offset = -1
			case "out-of-bounds":
				opts.historySpan.Length = int64(len(body))
			case "overlap":
				opts.historyItems[1].Offset = opts.historyItems[0].Offset
			case "outside-array":
				opts.historyItems[128].Length = int64(len(body))
			case "count":
				prefix.SourceCount++
			case "empty-prefix":
				prefix.Items = nil
			case "absent-prefix":
				prefix.Present = false
			}
			_, captured := capturedChatEnvelope(body, opts, &prefix)
			require.False(t, captured)
			fullOpts := opts
			fullOpts.historySpan, fullOpts.historyItems = jsonshape.Span{}, nil
			want, wantItems, wantErr := decodeChatRequest(body, fullOpts, &prefix, func() bool { return true })
			got, gotItems, gotErr := decodeChatRequest(body, opts, &prefix, func() bool { return true })
			require.Equal(t, wantErr, gotErr)
			require.Equal(t, want, got)
			require.Equal(t, wantItems, gotItems)
		})
	}
	body, opts, prefix := capturedEnvelopeFixture(t, []string{`{"role":"user","content":"small"}`}, 1, `"model":"fixture",`, `,"prompt_cache_key":"`+strings.Repeat("x", 4096)+`"`)
	_, captured := capturedChatEnvelope(body, opts, &prefix)
	require.False(t, captured, "controls copy must not outweigh eliminated history copies")
}

var envelopeBenchmarkResult *DecodedChat

func BenchmarkDecodeChatCapturedEnvelope(b *testing.B) {
	body, opts, prefix := capturedEnvelopeFixture(b, largeEnvelopeMessages(), 128, `"model":"fixture",`, `,"temperature":0.25,"stream":true`)
	for _, mode := range []string{"verified", "cold"} {
		b.Run(mode, func(b *testing.B) {
			var p *prefixreuse.VerifiedPrefix
			if mode == "verified" {
				p = &prefix
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, _, err := decodeChatRequest(body, opts, p, func() bool { return true })
				if err != nil || decoded == nil || len(decoded.Call.Messages) != 129 || decoded.Call.Messages[128].Parts[0].Text != "current suffix" {
					b.Fatalf("decode failed: %v", err)
				}
				envelopeBenchmarkResult = decoded
			}
		})
	}
}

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
	tools := aipapi.CloneCall(*call).Tools
	for i := range tools {
		tools[i].OriginalDeclaration = nil
	}
	require.Empty(t, call.Session.AuthoritativeSessionID)
	require.Empty(t, call.Session.ResumeToken)
	temperature, topP := 0.3, 0.75
	maxTokens, maxCompletionTokens, parallel := 65, 91, false
	fields := map[string]knownfields.Observation{
		"model":    {Got: string(call.Extensions[extModelJSONKey]), Want: `"fixture"`},
		"stream":   {Got: call.Invocation.DeliveryMode, Want: aipapi.DeliveryModeStreaming},
		"messages": {Got: call.Messages, Want: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("chat field guard")}}}},
		"tools": {Got: tools, Want: []aipapi.ToolDef{{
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
		"top_logprobs":          {Got: string(call.Extensions[openaicontrols.TopLogprobs]), Want: "7"},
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
