package stdhttp_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/refclient/refclienttest"
	"github.com/stretchr/testify/require"
)

func TestCodexAnthropicDogfood(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "loopback-key")
	const thinking = "fixture thinking before tool use"
	toolTurn := refanthropic.ThinkingTurnSSE(refanthropic.ThinkingTurn{
		Thinking: thinking, Signature: "fixture-signature", ToolID: pairToolID, ToolName: pairToolName, ToolInputJSON: pairToolArgs,
	})
	signatureOnly := refanthropic.ThinkingTurnSSE(refanthropic.ThinkingTurn{
		Thinking: thinking, Signature: "fixture-followup-signature", VisibleText: pairAnswer,
	})
	upstreamHandler := &pairUpstream{
		first:    refanthropic.NewHandler(refanthropic.Config{StreamSSE: toolTurn}),
		followup: refanthropic.NewHandler(refanthropic.Config{StreamSSE: strings.ReplaceAll(signatureOnly, thinking, "")}),
	}
	upstream := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstream.Close)

	root := refclienttest.ModuleRoot(t)
	example, err := os.ReadFile(filepath.Join(root, "config", "examples", "dogfood-codex-anthropic.yaml"))
	require.NoError(t, err)
	config := strings.Replace(string(example), "        models:", "        base_url: "+upstream.URL+"\n        models:", 1)
	config += "\nobservability:\n  metrics:\n    enabled: true\n    path: /metrics\n"
	path := filepath.Join(t.TempDir(), "dogfood.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	stack := startDogfoodHarness(t, path)

	// The sanitized Codex corpus carries these fields alongside function tools.
	request := map[string]any{
		"model": "claude-haiku-5-5", "stream": true, "store": false,
		"client_metadata":  map[string]string{"thread_id": "fixture-thread"},
		"include":          []string{"reasoning.encrypted_content"},
		"reasoning":        map[string]string{"effort": "low", "summary": "auto"},
		"prompt_cache_key": "fixture-cache-key",
		"tool_choice":      "auto", "parallel_tool_calls": true,
		"tools": []any{map[string]any{"type": "function", "name": pairToolName, "parameters": pairToolSchema(), "strict": false}},
	}
	post := func() (int, string) {
		t.Helper()
		body, err := json.Marshal(request)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.baseURL+"/v1/responses", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := stack.srv.Client().Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(raw)
	}

	user := map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": pairToolPrompt}}}
	request["input"] = []any{user}
	status, stream := post()
	require.Equal(t, http.StatusOK, status, stream)
	require.NotContains(t, stream, thinking)
	first := codexDogfoodCompletion(t, stream)
	require.Len(t, first.Output, 1)
	function := first.Output[0]
	require.Equal(t, "function_call", function["type"])
	require.Equal(t, pairToolName, function["name"])
	require.JSONEq(t, pairToolArgs, pairString(t, function["arguments"]))

	request["input"] = []any{user, function, map[string]any{
		"type": "function_call_output", "call_id": function["call_id"], "output": pairToolResult,
	}}
	status, stream = post()
	require.Equal(t, http.StatusOK, status, stream)
	second := codexDogfoodCompletion(t, stream)
	require.Len(t, second.Output, 1)
	require.Equal(t, pairAnswer, pairContentText(t, second.Output[0]["content"]))

	request["previous_response_id"] = first.ID
	status, stream = post()
	require.Equal(t, http.StatusBadRequest, status, stream)

	upstreamRequests := upstreamHandler.Requests()
	require.Len(t, upstreamRequests, 2)
	initial, followup := pairRequestBody(t, upstreamRequests[0]), pairRequestBody(t, upstreamRequests[1])
	for _, body := range []map[string]any{initial, followup} {
		require.Equal(t, "claude-haiku-5-5", body["model"])
		require.Equal(t, map[string]any{"effort": "low"}, body["output_config"])
		for _, field := range []string{"store", "client_metadata", "include", "reasoning", "prompt_cache_key"} {
			require.NotContains(t, body, field)
		}
	}
	assertPairToolRequest(t, "anthropic", initial, followup, pairString(t, function["call_id"]), false)

	metricsRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.baseURL+"/metrics", nil)
	require.NoError(t, err)
	metrics, err := stack.srv.Client().Do(metricsRequest)
	require.NoError(t, err)
	defer func() { require.NoError(t, metrics.Body.Close()) }()
	require.Equal(t, http.StatusOK, metrics.StatusCode)
	scrape, err := io.ReadAll(metrics.Body)
	require.NoError(t, err)
	require.Contains(t, string(scrape), `aip_protocol_field_degradations_total{field="output.reasoning",policy="serve",protocol="openai-responses",reason="unreplayable_reasoning"} 2`)
	for _, field := range []string{"client_metadata", "include", "reasoning.summary", "prompt_cache_key"} {
		require.Contains(t, string(scrape), fmt.Sprintf(`aip_protocol_field_degradations_total{field=%q,policy="serve",protocol="openai-responses",reason="unsupported_field"} 2`, field))
	}
}

type codexDogfoodResponse struct {
	ID     string           `json:"id"`
	Store  *bool            `json:"store"`
	Output []map[string]any `json:"output"`
}

func codexDogfoodCompletion(t *testing.T, stream string) codexDogfoodResponse {
	t.Helper()
	require.NotContains(t, stream, `"encrypted_content":"`)
	for line := range strings.SplitSeq(stream, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || !strings.Contains(data, `"type":"response.completed"`) {
			continue
		}
		var event struct {
			Response codexDogfoodResponse `json:"response"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &event))
		require.NotEmpty(t, event.Response.ID)
		require.NotNil(t, event.Response.Store)
		require.False(t, *event.Response.Store)
		return event.Response
	}
	t.Fatalf("missing response.completed in %s", stream)
	return codexDogfoodResponse{}
}
