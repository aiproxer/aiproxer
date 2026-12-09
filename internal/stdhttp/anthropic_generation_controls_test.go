package stdhttp_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/require"
)

// Anthropic Messages legacy request fields and modern API removals:
// https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01
// https://platform.claude.com/docs/en/api/migration-2026-10-21
// Modes and sampling compatibility: https://platform.claude.com/docs/en/build-with-claude/thinking
func TestAnthropicGenerationControlsNative(t *testing.T) {
	t.Parallel()
	stack, capture := startPairStack(t, pairBackends[2], pairText)
	client := newPairAnthropic(stack)
	topK := int64(5)
	var zeroTopK int64

	for _, tc := range []struct {
		name         string
		thinking     anthropic.ThinkingConfigParamUnion
		topK         *int64
		wantThinking string
	}{
		{name: "enabled", thinking: anthropic.ThinkingConfigParamOfEnabled(1024), wantThinking: `{"type":"enabled","budget_tokens":1024}`},
		{name: "disabled", thinking: anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}, topK: &topK, wantThinking: `{"type":"disabled"}`},
		{name: "explicit zero", topK: &zeroTopK, wantThinking: `null`},
		{name: "adaptive", thinking: anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}}, wantThinking: `{"type":"adaptive"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := pairAnthropicParams(pairOptions{})
			params.MaxTokens = 2048
			params.Thinking = tc.thinking
			params.StopSequences = []string{"END", "done"}
			params.Metadata.UserID = anthropic.String("fixture_user")
			if tc.topK != nil {
				params.TopK = anthropic.Int(*tc.topK)
			}
			before := len(capture.Requests())
			msg, err := client.CreateMessage(t.Context(), params)
			require.NoError(t, err)
			require.NotEmpty(t, msg.Content)
			requests := capture.Requests()[before:]
			require.Len(t, requests, 1)
			require.Equal(t, "2023-06-01", requests[0].Header.Get("Anthropic-Version"))
			body := pairRequestBody(t, requests[0])
			require.JSONEq(t, tc.wantThinking, marshalPairControl(t, body["thinking"]))
			require.Equal(t, []any{"END", "done"}, body["stop_sequences"])
			require.Equal(t, "fixture_user", pairObject(t, body["metadata"])["user_id"])
			if tc.topK != nil {
				require.EqualValues(t, *tc.topK, body["top_k"])
			}
		})
	}
}

// Chat, Responses, and Gemini generation schemas:
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// https://developers.openai.com/api/reference/resources/responses/methods/create
// https://developers.openai.com/api/docs/models/gpt-5.4-mini
// https://ai.google.dev/api/generate-content
// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking
func TestAnthropicGenerationControlsCrossProtocol(t *testing.T) {
	t.Parallel()
	for _, i := range []int{0, 1, 3} {
		backend := pairBackends[i]
		t.Run(backend.name, func(t *testing.T) {
			stack, capture := startPairStack(t, backend, pairText)
			params := pairAnthropicParams(pairOptions{})
			params.MaxTokens = 2048
			model := "gpt-5.4-mini"
			if backend.name == "gemini" {
				model = "gemini-2.5-flash"
			}
			params.Model = anthropic.Model(backend.kind + ":" + model)
			params.Thinking = anthropic.ThinkingConfigParamOfEnabled(1024)
			params.StopSequences = []string{"END"}
			msg, err := newPairAnthropic(stack).CreateMessage(t.Context(), params)
			require.NoError(t, err)
			require.NotEmpty(t, msg.Content)
			requests := capture.Requests()
			require.Len(t, requests, 1)
			body := pairRequestBody(t, requests[0])
			require.NotContains(t, body, "thinking")
			require.NotContains(t, body, "stop_sequences")
			switch backend.name {
			case "chat":
				require.Equal(t, []any{"END"}, body["stop"])
				require.Equal(t, "low", body["reasoning_effort"])
			case "responses":
				require.NotContains(t, body, "stop")
				require.Equal(t, "low", pairObject(t, body["reasoning"])["effort"])
			case "gemini":
				generation := pairObject(t, body["generationConfig"])
				require.Equal(t, []any{"END"}, generation["stopSequences"])
				require.EqualValues(t, 1024, pairObject(t, generation["thinkingConfig"])["thinkingBudget"])
			}
		})
	}
}

func marshalPairControl(t *testing.T, control any) string {
	t.Helper()
	result, err := json.Marshal(control)
	require.NoError(t, err)
	return string(result)
}

func TestAnthropicGenerationControlsStrictFallback(t *testing.T) {
	t.Parallel()
	responses := pairReferenceBackend("responses", pairText)
	unsupported := httptest.NewServer(responses)
	t.Cleanup(unsupported.Close)
	messages := pairReferenceBackend("anthropic", pairText)
	native := httptest.NewServer(messages)
	t.Cleanup(native.Close)

	cfg := fmt.Sprintf(`
server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 2
  default_route: "openai-responses:gpt-5.4-mini|anthropic:claude-sonnet-4-6"
  protocol_compatibility: reject
continuity:
  in_memory: true
  store: memory
secure_session:
  store: memory
  non_durable_warning: silent
logging:
  level: error
plugins:
  frontends:
    - id: anthropic
      enabled: true
  backends:
    - id: openai-responses
      enabled: true
      config:
        base_url: %q
    - id: anthropic
      enabled: true
      config:
        base_url: %q
`, unsupported.URL+"/v1", native.URL)
	path := filepath.Join(t.TempDir(), "strict-controls.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	stack := startDogfoodHarness(t, path)
	params := pairAnthropicParams(pairOptions{})
	params.StopSequences = []string{"END"}
	params.Thinking = anthropic.ThinkingConfigParamOfEnabled(1024)
	params.MaxTokens = 2048

	msg, err := newPairAnthropic(stack).CreateMessage(t.Context(), params)
	require.NoError(t, err)
	require.NotEmpty(t, msg.Content)
	require.Empty(t, responses.Requests(), "strict policy must exclude a candidate before its upstream")
	requests := messages.Requests()
	require.Len(t, requests, 1)
	body := pairRequestBody(t, requests[0])
	require.Equal(t, []any{"END"}, body["stop_sequences"])
	require.EqualValues(t, 1024, pairObject(t, body["thinking"])["budget_tokens"])
}
