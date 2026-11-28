package stdhttp_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/stretchr/testify/require"
)

// OpenAI Chat Completions request controls and participant names:
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
func TestChatRequestControlsNative(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		stop openai.ChatCompletionNewParamsStopUnion
		bias map[string]int64
		want string
	}{
		{name: "scalar stop and explicit empty bias", stop: openai.ChatCompletionNewParamsStopUnion{OfString: openai.String("END")}, bias: map[string]int64{}, want: `"END"`},
		{name: "ordered stop list and token bias", stop: openai.ChatCompletionNewParamsStopUnion{OfStringArray: []string{"END", "done"}}, bias: map[string]int64{"123": -5}, want: `["END","done"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stack, capture := startPairStack(t, pairBackends[0], pairText)
			params := pairChatParams(pairOptions{history: true})
			params.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
			params.Messages[0].OfSystem.Name = openai.String("director")
			params.Messages[1].OfUser.Name = openai.String("participant")
			params.Messages[2].OfAssistant.Name = openai.String("assistant-history")
			params.Stop = tc.stop
			params.Seed = openai.Int(0)
			params.PresencePenalty = openai.Float(0)
			params.FrequencyPenalty = openai.Float(-0.5)
			params.LogitBias = tc.bias

			before := len(capture.Requests())
			completion, err := newPairChat(stack).CreateChatCompletion(t.Context(), params)
			require.NoError(t, err)
			require.Len(t, completion.Choices, 1)
			requests := capture.Requests()[before:]
			require.Len(t, requests, 1)
			body := pairRequestBody(t, requests[0])
			require.JSONEq(t, tc.want, marshalPairControl(t, body["stop"]))
			require.JSONEq(t, marshalPairControl(t, tc.bias), marshalPairControl(t, body["logit_bias"]))
			require.EqualValues(t, 0, body["seed"])
			require.EqualValues(t, 0, body["presence_penalty"])
			require.EqualValues(t, -0.5, body["frequency_penalty"])
			messages := pairObjects(t, body["messages"])
			require.GreaterOrEqual(t, len(messages), 3)
			for i, name := range []string{"director", "participant", "assistant-history"} {
				require.Equal(t, name, messages[i]["name"])
			}
		})
	}
}

func TestChatRequestControlsNamedInstructions(t *testing.T) {
	t.Parallel()
	stack, capture := startPairStack(t, pairBackends[0], pairText)
	params := pairChatParams(pairOptions{})
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
	parts := []openai.ChatCompletionContentPartTextParam{{Text: "first instruction"}, {Text: "second instruction"}}
	system := openai.SystemMessage(parts)
	system.OfSystem.Name = openai.String("system-speaker")
	developer := openai.DeveloperMessage(parts)
	developer.OfDeveloper.Name = openai.String("developer-speaker")
	params.Messages = append([]openai.ChatCompletionMessageParamUnion{system, developer}, params.Messages...)

	_, err := newPairChat(stack).CreateChatCompletion(t.Context(), params)
	require.NoError(t, err)
	requests := capture.Requests()
	require.Len(t, requests, 1)
	messages := pairObjects(t, pairRequestBody(t, requests[0])["messages"])
	require.Len(t, messages, 3)
	for i, role := range []string{"system", "developer"} {
		require.Equal(t, role, messages[i]["role"])
		require.Equal(t, role+"-speaker", messages[i]["name"])
		require.Equal(t, []map[string]any{
			{"type": "text", "text": "first instruction"},
			{"type": "text", "text": "second instruction"},
		}, pairObjects(t, messages[i]["content"]))
	}
}

// Gemini GenerateContent supports seed, sampling penalties and stopSequences:
// https://ai.google.dev/api/generate-content
func TestChatRequestControlsGemini(t *testing.T) {
	t.Parallel()
	stack, capture := startPairStack(t, pairBackends[3], pairText)
	params := pairChatParams(pairOptions{})
	params.Model = "gemini:gemini-2.5-flash"
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
	params.Messages[0].OfUser.Name = openai.String("participant")
	developer := openai.DeveloperMessage("leading instruction")
	developer.OfDeveloper.Name = openai.String("developer-speaker")
	params.Messages = append([]openai.ChatCompletionMessageParamUnion{developer}, params.Messages...)
	params.Seed = openai.Int(0)
	params.PresencePenalty = openai.Float(0)
	params.FrequencyPenalty = openai.Float(-0.5)
	params.Stop.OfString = openai.String("END")
	params.LogitBias = map[string]int64{"123": -5}

	_, err := newPairChat(stack).CreateChatCompletion(t.Context(), params)
	require.NoError(t, err)
	requests := capture.Requests()
	require.Len(t, requests, 1)
	body := pairRequestBody(t, requests[0])
	instruction := pairObject(t, body["systemInstruction"])
	require.Equal(t, "leading instruction", pairOnlyObject(t, instruction["parts"])["text"])
	generation := pairObject(t, body["generationConfig"])
	require.Equal(t, []any{"END"}, generation["stopSequences"])
	require.EqualValues(t, 0, generation["seed"])
	require.EqualValues(t, 0, generation["presencePenalty"])
	require.EqualValues(t, -0.5, generation["frequencyPenalty"])
	require.NotContains(t, string(requests[0].Body), "participant")
	require.NotContains(t, string(requests[0].Body), "developer-speaker")
	require.NotContains(t, string(requests[0].Body), "logit_bias")
}

// The suffix insertion parameter belongs to legacy Completions:
// https://developers.openai.com/api/reference/resources/completions/methods/create
func TestChatRequestControlsPolicy(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"degrade", "reject"} {
		t.Run(policy, func(t *testing.T) {
			t.Parallel()
			capture := pairReferenceBackend("chat", pairText)
			upstream := httptest.NewServer(capture)
			t.Cleanup(upstream.Close)
			cfg := fmt.Sprintf(`
server:
  address: "127.0.0.1:0"
  large_payload_fast_path:
    enabled: true
    threshold_bytes: 4096
    memory_spool_bytes: 32768
    max_inflight_spool_bytes: 1048576
    max_semantic_fact_bytes: 65536
    spool_dir: %q
routing:
  max_attempts: 1
  default_route: "openai-legacy:gpt-4o"
  protocol_compatibility: %s
continuity:
  in_memory: true
  store: memory
logging:
  level: error
observability:
  metrics:
    enabled: true
    path: /metrics
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
  backends:
    - id: openai-legacy
      enabled: true
      config:
        base_url: %q
`, t.TempDir(), policy, upstream.URL+"/v1")
			path := filepath.Join(t.TempDir(), "chat-controls.yaml")
			require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
			stack := startDogfoodHarness(t, path)
			for _, size := range []int{8, 8 << 10} {
				payload := fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","name":"participant","content":%q}],"seed":0,"suffix":"","stream":true}`, strings.Repeat("a", size))
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.baseURL+"/v1/chat/completions", strings.NewReader(payload))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				before := len(capture.Requests())
				response, err := stack.srv.Client().Do(request)
				require.NoError(t, err)
				responseBody, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				requests := capture.Requests()[before:]
				if policy == "reject" {
					require.Equal(t, http.StatusBadRequest, response.StatusCode, "%s", responseBody)
					require.Contains(t, string(responseBody), "suffix")
					require.Empty(t, requests)
					continue
				}
				require.Equal(t, http.StatusOK, response.StatusCode, "%s", responseBody)
				require.Contains(t, string(responseBody), "data: [DONE]")
				require.Len(t, requests, 1)
				body := pairRequestBody(t, requests[0])
				require.EqualValues(t, 0, body["seed"])
				require.Equal(t, "participant", pairOnlyObject(t, body["messages"])["name"])
				require.NotContains(t, body, "suffix")
			}

			if policy == "degrade" {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.baseURL+"/metrics", nil)
				require.NoError(t, err)
				response, err := stack.srv.Client().Do(request)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Contains(t, string(body), `aip_protocol_field_degradations_total{field="suffix",policy="serve",protocol="openai-legacy",reason="unsupported_field"} 2`)
			}
		})
	}
}
