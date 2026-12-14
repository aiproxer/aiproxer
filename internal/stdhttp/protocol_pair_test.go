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
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/refbackend"
	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	refgemini "github.com/aiproxer/aiproxer/internal/refbackend/gemini"
	refchat "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	refresponses "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	refor "github.com/aiproxer/aiproxer/internal/refbackend/openresponses"
	"github.com/aiproxer/aiproxer/internal/refbackend/wire"
	"github.com/stretchr/testify/require"
)

const (
	pairInstruction  = "Answer using the established context."
	pairFirstTurn    = "My project is the transit map."
	pairPriorAnswer  = "I have noted the project."
	pairLastTurn     = "Which project did I mention?"
	pairAnswer       = "The transit map."
	pairModel        = "matrix-model"
	pairDefaultModel = "matrix-default"
	pairTemperature  = 0.625
	pairMaxTokens    = 128
)

type pairServer interface {
	http.Handler
	Requests() []refbackend.Request
}

type pairUpstream struct {
	first    pairServer
	followup pairServer
	lastPath atomic.Pointer[string]
}

func (u *pairUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		u.first.ServeHTTP(w, r)
		return
	}
	path := r.URL.Path
	previous := u.lastPath.Swap(&path)
	if u.followup != nil && previous != nil {
		u.followup.ServeHTTP(w, r)
		return
	}
	u.first.ServeHTTP(w, r)
}

func (u *pairUpstream) Requests() []refbackend.Request {
	requests := u.first.Requests()
	if u.followup != nil {
		requests = append(requests, u.followup.Requests()...)
	}
	return requests
}

func pairRequestBody(t *testing.T, req refbackend.Request) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(req.Body, &body))
	require.NotNil(t, body)
	return body
}

type pairBackend struct {
	name     string
	kind     string
	base     string
	validate func([]byte) (map[string]any, error)
}

var pairBackends = []pairBackend{
	{name: "chat", kind: "openai-legacy", base: "/v1", validate: wire.ValidateChat},
	{name: "responses", kind: "openai-responses", base: "/v1", validate: wire.ValidateResponses},
	{name: "anthropic", kind: "anthropic", validate: func(body []byte) (map[string]any, error) {
		return wire.ValidateMessages(body, false)
	}},
	{name: "gemini", kind: "gemini", validate: wire.ValidateGenerateContent},
	{name: "openresponses", kind: "custom-openresponses-compatible", validate: func(body []byte) (map[string]any, error) {
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			return nil, err
		}
		return decoded, nil
	}},
}

// The upstream objects follow these vendor contracts, using their named
// instruction, model, history, sampling, usage, and termination fields.
// Chat Completions request and messages:
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// Chat chunk choices and usage:
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events
// Responses create request and output:
// https://developers.openai.com/api/reference/resources/responses/methods/create
// Anthropic Messages system, request controls, and stop reason:
// https://platform.claude.com/docs/en/api/python/messages/create
// Gemini GenerateContentRequest, GenerationConfig, Candidate, and UsageMetadata:
// https://ai.google.dev/api/generate-content
func TestProtocolPairs(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
		t.Setenv(name, "test-protocol-pair-key")
	}
	for _, backend := range pairBackends {
		t.Run(backend.name, func(t *testing.T) {
			stack, requests := startPairStackWithDefaultModel(t, backend, pairText, pairDefaultModel)
			failStack, failedRequests := startPairStackWithDefaultModel(t, backend, pairError, pairDefaultModel)
			for _, frontend := range pairFrontends {
				t.Run(frontend.name, func(t *testing.T) {
					start := len(requests.Requests())
					frontend.stream(t, stack, pairOptions{history: true, sampling: true})
					got := requests.Requests()[start:]
					require.Len(t, got, 1)
					assertPairTextRequest(t, backend, pairRequestBody(t, got[0]), requests.lastPath.Load(), frontend.name)

					t.Run("DeviationOpaqueUpstreamError", func(t *testing.T) {
						// Intentional deviation from upstream 400 per the proxy's opaque
						// error contract, as exercised by TestAnthropicFrontendUpstream400WithoutInlineSystem_Unchanged.
						start := len(failedRequests.Requests())
						frontend.upstreamError(t, failStack)
						requests := failedRequests.Requests()[start:]
						require.Len(t, requests, 1)
						// A schema rejection would also become an opaque frontend 500.
						_, err := backend.validate(requests[0].Body)
						require.NoError(t, err, "upstream request must reach the forced error")
					})
				})
			}
		})
	}
}

// The OpenAI and Anthropic references define the request-level effort names
// and the low effort value used on supported models.
// https://developers.openai.com/api/docs/guides/reasoning#reasoning-effort
// https://platform.claude.com/docs/en/api/messages/create
func TestProtocolPairReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, backend := range pairBackends {
		if backend.name == "gemini" || backend.name == "openresponses" {
			continue
		}
		t.Run(backend.name, func(t *testing.T) {
			t.Parallel()
			stack, capture := startPairStack(t, backend, pairText)
			for _, frontend := range pairFrontends {
				if frontend.name != "chat" && frontend.name != "anthropic" && frontend.name != "responses" {
					continue
				}
				t.Run(frontend.name, func(t *testing.T) {
					start := len(capture.Requests())
					frontend.stream(t, stack, pairOptions{effort: true})
					requests := capture.Requests()[start:]
					require.Len(t, requests, 1)
					body := pairRequestBody(t, requests[0])
					switch backend.name {
					case "chat":
						require.Equal(t, "low", body["reasoning_effort"])
					case "responses":
						require.Equal(t, "low", pairObject(t, body["reasoning"])["effort"])
					case "anthropic":
						require.Equal(t, "low", pairObject(t, body["output_config"])["effort"])
					}
				})
			}
		})
	}
}

func startPairStack(t *testing.T, backend pairBackend, scenario pairScenario) (dogfoodHarness, *pairUpstream) {
	t.Helper()
	return startPairStackWithDefaultModel(t, backend, scenario, pairModel)
}

func startPairStackWithDefaultModel(t *testing.T, backend pairBackend, scenario pairScenario, defaultModel string) (dogfoodHarness, *pairUpstream) {
	t.Helper()
	capture := &pairUpstream{first: pairReferenceBackend(backend.name, scenario)}
	if scenario == pairTools {
		capture.followup = pairReferenceBackend(backend.name, pairText)
	}
	t.Cleanup(func() {
		if t.Failed() {
			for _, request := range capture.Requests() {
				t.Logf("upstream request: %s", request.Body)
			}
		}
	})
	var handler http.Handler = capture
	if defaultModel != pairModel {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":%q},{"id":%q}]}`, defaultModel, pairModel)
		})
		mux.HandleFunc("GET /v1beta/models", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"models":[{"name":%q},{"name":%q}]}`, "models/"+defaultModel, "models/"+pairModel)
		})
		mux.Handle("/", capture)
		handler = mux
	}
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	backendEntry := fmt.Sprintf("    - id: %s\n      enabled: true\n      config:\n        base_url: %q\n", backend.kind, upstream.URL+backend.base)
	if backend.name == "openresponses" {
		backendEntry = fmt.Sprintf(`    - id: custom-openresponses-compatible
      enabled: true
      config:
        backend_prefix: custom-openresponses-compatible
        base_url: %q
        models:
          source: inline
          items:
            - canonical_id: custom-openresponses-compatible/%s
              native_id: %s
            - canonical_id: custom-openresponses-compatible/%s
              native_id: %s
`, upstream.URL, defaultModel, defaultModel, pairModel, pairModel)
	}
	config := fmt.Sprintf(`
server:
  address: "127.0.0.1:0"
routing:
  max_attempts: 1
  default_route: %q
continuity:
  in_memory: true
  store: memory
secure_session:
  store: memory
  non_durable_warning: silent
logging:
  level: error
  format: text
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
    - id: openai-responses
      enabled: true
    - id: anthropic
      enabled: true
    - id: gemini
      enabled: true
    - id: openresponses
      enabled: true
  backends:
%s`, backend.kind+":"+defaultModel, backendEntry)
	path := filepath.Join(t.TempDir(), "protocol-pair.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return startDogfoodHarness(t, path), capture
}

type pairScenario int

const (
	pairText pairScenario = iota
	pairError
	pairTools
)

const pairPrivateError = "provider-internal-detail"

func pairReferenceBackend(name string, scenario pairScenario) pairServer {
	var status int
	var chatSSE, responsesSSE, anthropicSSE, geminiSSE string
	var chatJSON, responsesJSON string
	if scenario == pairError {
		status = http.StatusBadRequest
	}
	if scenario == pairText {
		chatSSE, responsesSSE, anthropicSSE, geminiSSE = pairChatSSE, pairResponsesSSE, pairAnthropicSSE, pairGeminiSSE
		chatJSON = pairChatJSON
		responsesJSON = refresponses.ScriptedTurnJSON(refresponses.ScriptedTurn{ResponseID: "resp_pair", VisibleText: pairAnswer})
	}
	if scenario == pairTools {
		chatSSE, anthropicSSE, geminiSSE = pairChatToolSSE, pairAnthropicToolSSE, pairGeminiToolSSE
		chatJSON = pairChatToolJSON
	}
	openAIError := `{"error":{"type":"invalid_request_error","message":"` + pairPrivateError + `"}}`
	switch name {
	case "chat":
		return refchat.NewHandler(refchat.Config{
			StreamSSE: chatSSE, NonStreamJSON: chatJSON, ForcedHTTPStatus: status, ForcedErrorJSON: openAIError,
		})
	case "responses":
		cfg := refresponses.Config{
			StreamSSE: responsesSSE, NonStreamJSON: responsesJSON, ForcedHTTPStatus: status, ForcedErrorJSON: openAIError,
		}
		if scenario == pairTools {
			cfg.Responder = refresponses.ScriptedResponder([]refresponses.ScriptedTurn{{
				ResponseID: "resp_pair_tool",
				Tool:       &refresponses.ToolCall{ID: pairToolID, Name: pairToolName, Arguments: pairToolArgs},
			}})
		}
		return refresponses.NewHandler(cfg)
	case "anthropic":
		return refanthropic.NewHandler(refanthropic.Config{
			StreamSSE: anthropicSSE, ForcedHTTPStatus: status,
			ForcedErrorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"` + pairPrivateError + `"}}`,
		})
	case "gemini":
		return refgemini.NewHandler(refgemini.Config{
			StreamSSE: geminiSSE, ForcedHTTPStatus: status,
			ForcedErrorJSON: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"` + pairPrivateError + `"}}`,
		})
	case "openresponses":
		return pairOpenResponsesBackend(scenario)
	default:
		panic("unknown reference backend: " + name)
	}
}

// pairORAdapter adapts the independent OpenResponses reference emulator to
// the pairServer surface shared by the other reference backends. The proxy
// drives this backend streaming for streaming clients and non-streaming for
// collected clients, so the adapter selects the script matching the
// request's stream flag (the emulator serves one mode per script).
type pairORAdapter struct {
	server *refor.Server
	jsonID string
	sseID  string
}

func (a *pairORAdapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.jsonID != a.sseID {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
			var probe struct {
				Stream bool `json:"stream"`
			}
			_ = json.Unmarshal(body, &probe)
			id := a.sseID
			if !probe.Stream {
				id = a.jsonID
			}
			_ = a.server.Select(id)
		}
	}
	a.server.Handler().ServeHTTP(w, r)
}

func (a *pairORAdapter) Requests() []refbackend.Request {
	var out []refbackend.Request
	for _, obs := range a.server.Capture().Observations() {
		if obs.Method != http.MethodPost {
			continue
		}
		out = append(out, refbackend.Request{Body: obs.Body, Header: obs.Headers})
	}
	return out
}

func pairOpenResponsesBackend(scenario pairScenario) pairServer {
	server := refor.NewServer(refor.Options{AllowMissingBearer: true})
	usage := refor.Usage{InputTokens: 3, OutputTokens: 7, TotalTokens: 10}
	text := refor.NewResource("resp_pair", pairModel, 1715620000,
		[]refor.Item{refor.NewMessageItem("assistant", "output_text", pairAnswer)}).WithUsage(usage)
	adapter := &pairORAdapter{server: server}
	register := func(script *refor.Script) {
		if err := server.Register(script); err != nil {
			panic(err)
		}
	}
	bothModes := func(id string, resource *refor.Resource) {
		register(&refor.Script{ID: id + "-json", Description: "pair " + id + " json", Mode: refor.ModeJSON, Resource: resource})
		register(&refor.Script{ID: id + "-sse", Description: "pair " + id + " sse", Mode: refor.ModeSSE, Resource: resource})
		adapter.jsonID = id + "-json"
		adapter.sseID = id + "-sse"
	}
	switch scenario {
	case pairError:
		register(&refor.Script{
			ID: "pair-error", Description: "pair upstream error", Mode: refor.ModeJSON, Resource: text,
			Error: &refor.ErrorStep{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: pairPrivateError},
		})
		adapter.jsonID = "pair-error"
		adapter.sseID = "pair-error"
	case pairTools:
		tool := refor.NewResource("resp_pair_tool", pairModel, 1715620000,
			[]refor.Item{refor.NewFunctionCallItem("fc_pair_tool", pairToolID, pairToolName, pairToolArgs)}).WithUsage(usage)
		bothModes("pair-tool", tool)
	default:
		bothModes("pair-text", text)
	}
	if err := server.Select(adapter.sseID); err != nil {
		panic(err)
	}
	return adapter
}

func assertPairTextRequest(t *testing.T, backend pairBackend, body map[string]any, path *string, frontend string) {
	t.Helper()
	if backend.name == "gemini" {
		require.NotNil(t, path)
		require.Equal(t, "/v1beta/models/"+pairModel+":streamGenerateContent", *path)
	} else {
		require.Equal(t, pairModel, body["model"])
		require.Equal(t, true, body["stream"])
	}
	switch backend.name {
	case "chat":
		require.Equal(t, pairTemperature, body["temperature"])
		require.Equal(t, float64(pairMaxTokens), body["max_tokens"])
		messages := pairObjects(t, body["messages"])
		require.Len(t, messages, 4)
		require.Contains(t, []string{"system", "developer"}, messages[0]["role"])
		require.Equal(t, pairInstruction, pairContentText(t, messages[0]["content"]))
		assertPairHistory(t, messages[1:], "assistant")
	case "responses":
		require.Equal(t, pairTemperature, body["temperature"])
		require.Equal(t, float64(pairMaxTokens), body["max_output_tokens"])
		items := pairObjects(t, body["input"])
		if frontend == "chat" {
			require.Len(t, items, 4)
			require.Contains(t, []string{"system", "developer"}, items[0]["role"])
			require.Equal(t, pairInstruction, pairContentText(t, items[0]["content"]))
			items = items[1:]
		} else {
			require.Equal(t, pairInstruction, body["instructions"])
		}
		assertPairHistory(t, items, "assistant")
	case "anthropic":
		require.Equal(t, pairTemperature, body["temperature"])
		require.Equal(t, float64(pairMaxTokens), body["max_tokens"])
		require.Equal(t, pairInstruction, pairContentText(t, body["system"]))
		assertPairHistory(t, pairObjects(t, body["messages"]), "assistant")
	case "openresponses":
		require.Equal(t, pairTemperature, body["temperature"])
		require.Equal(t, float64(pairMaxTokens), body["max_output_tokens"])
		items := pairObjects(t, body["input"])
		if instructions, ok := body["instructions"].(string); ok && instructions != "" {
			require.Equal(t, pairInstruction, instructions)
		} else {
			require.NotEmpty(t, items)
			require.Contains(t, []string{"system", "developer"}, items[0]["role"])
			require.Equal(t, pairInstruction, pairContentText(t, items[0]["content"]))
			items = items[1:]
		}
		assertPairHistory(t, items, "assistant")
	case "gemini":
		cfg := pairObject(t, body["generationConfig"])
		require.Equal(t, pairTemperature, cfg["temperature"])
		require.Equal(t, float64(pairMaxTokens), cfg["maxOutputTokens"])
		instruction := pairObject(t, body["systemInstruction"])
		require.Equal(t, pairInstruction, pairContentText(t, instruction["parts"]))
		assertPairHistory(t, pairObjects(t, body["contents"]), "model")
	}
}

func assertPairHistory(t *testing.T, messages []map[string]any, assistant string) {
	t.Helper()
	require.Len(t, messages, 3)
	for i, expected := range []struct{ role, text string }{
		{"user", pairFirstTurn},
		{assistant, pairPriorAnswer},
		{"user", pairLastTurn},
	} {
		require.Equal(t, expected.role, messages[i]["role"], "turn %d", i)
		content := messages[i]["content"]
		if assistant == "model" {
			content = messages[i]["parts"]
		}
		require.Equal(t, expected.text, pairContentText(t, content), "turn %d", i)
	}
}

func pairContentText(t *testing.T, content any) string {
	t.Helper()
	if text, ok := content.(string); ok {
		return text
	}
	parts := pairObjects(t, content)
	require.Len(t, parts, 1)
	text, ok := parts[0]["text"].(string)
	require.True(t, ok, "missing text in %v", parts[0])
	return text
}

func pairObjects(t *testing.T, value any) []map[string]any {
	t.Helper()
	items, ok := value.([]any)
	require.True(t, ok, "wanted a JSON array, got %v", value)
	out := make([]map[string]any, len(items))
	for i, item := range items {
		out[i] = pairObject(t, item)
	}
	return out
}

func pairObject(t *testing.T, item any) map[string]any {
	t.Helper()
	obj, ok := item.(map[string]any)
	require.True(t, ok, "wanted a JSON object, got %v", item)
	return obj
}

const pairChatSSE = `data: {"id":"chatcmpl_pair","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[{"index":0,"delta":{"role":"assistant","content":"The "},"finish_reason":null}]}

data: {"id":"chatcmpl_pair","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[{"index":0,"delta":{"content":"transit map."},"finish_reason":null}]}

data: {"id":"chatcmpl_pair","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chatcmpl_pair","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}

data: [DONE]

`

const pairResponsesSSE = `event: response.created
data: {"type":"response.created","sequence_number":1,"response":{"id":"resp_pair","object":"response","created_at":1715620000,"status":"in_progress","model":"matrix-model","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"type":"message","id":"msg_pair","status":"in_progress","role":"assistant","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":3,"output_index":0,"item_id":"msg_pair","content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":4,"output_index":0,"item_id":"msg_pair","content_index":0,"delta":"The "}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":5,"output_index":0,"item_id":"msg_pair","content_index":0,"delta":"transit map."}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":6,"output_index":0,"item_id":"msg_pair","content_index":0,"text":"The transit map."}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":7,"output_index":0,"item_id":"msg_pair","content_index":0,"part":{"type":"output_text","text":"The transit map.","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"type":"message","id":"msg_pair","status":"completed","role":"assistant","content":[{"type":"output_text","text":"The transit map.","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","sequence_number":9,"response":{"id":"resp_pair","object":"response","created_at":1715620000,"status":"completed","model":"matrix-model","output":[{"type":"message","id":"msg_pair","status":"completed","role":"assistant","content":[{"type":"output_text","text":"The transit map.","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":7,"total_tokens":10}}}

data: [DONE]

`

const pairAnthropicSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_pair","type":"message","role":"assistant","model":"matrix-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"transit map."}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`

const pairGeminiSSE = `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"The "}]}}]}

data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"transit map."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":7,"totalTokenCount":10}}

`

const pairChatJSON = `{"id":"chatcmpl_pair","object":"chat.completion","created":1715620000,"model":"matrix-model","choices":[{"index":0,"message":{"role":"assistant","content":"The transit map."},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}`

const pairAnthropicToolSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_pair_tool","type":"message","role":"assistant","model":"matrix-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_1","name":"weather","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Warsaw\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`

const pairGeminiToolSSE = `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"name":"weather","args":{"city":"Warsaw"},"id":"call_1"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":7,"totalTokenCount":10}}

`

const pairChatToolJSON = `{"id":"chatcmpl_pair_tool","object":"chat.completion","created":1715620000,"model":"matrix-model","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Warsaw\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}`

const pairChatToolSSE = `data: {"id":"chatcmpl_pair_tool","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Warsaw\"}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl_pair_tool","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"chatcmpl_pair_tool","object":"chat.completion.chunk","created":1715620000,"model":"matrix-model","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}

data: [DONE]

`
