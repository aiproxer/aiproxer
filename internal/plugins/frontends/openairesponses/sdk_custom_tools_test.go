package openairesponses_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	chat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	native "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/require"
)

const customOutputItem = `{"type":"custom_tool_call","id":"ctc_vendor","call_id":"call_original","name":"apply_patch","input":"hello\nworld","status":"completed"}`

// https://developers.openai.com/api/reference/resources/responses/streaming-events
// response.output_item.added, response.custom_tool_call_input.delta and .done,
// response.output_item.done, and response.completed.
const customNativeSSE = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_native","status":"in_progress"}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"custom_tool_call","id":"ctc_vendor","call_id":"call_original","name":"apply_patch","input":"","status":"in_progress"}}

event: response.custom_tool_call_input.delta
data: {"type":"response.custom_tool_call_input.delta","sequence_number":2,"output_index":0,"item_id":"ctc_vendor","delta":"hello"}

event: response.custom_tool_call_input.delta
data: {"type":"response.custom_tool_call_input.delta","sequence_number":3,"output_index":0,"item_id":"ctc_vendor","delta":"\nworld"}

event: response.custom_tool_call_input.done
data: {"type":"response.custom_tool_call_input.done","sequence_number":4,"output_index":0,"item_id":"ctc_vendor","input":"hello\nworld"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":` + customOutputItem + `}

event: response.completed
data: {"type":"response.completed","sequence_number":6,"response":{"id":"resp_native","status":"completed","output":[` + customOutputItem + `]}}

`

// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// Streaming ChatCompletionChunk choices.delta.tool_calls. The function schema
// is the compatibility projection specified in the approved req 2.2.
const customChatSSE = `data: {"id":"chatcmpl_up","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_original","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"hello"}}]}}]}

data: {"id":"chatcmpl_up","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\\nworld\"}"}}]}}]}

data: {"id":"chatcmpl_up","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

type customSDKVariant struct {
	name, itemID, path, stream, collected, followup string
	backend                                         func(string, *http.Client) execbackend.Backend
}

func customSDKVariants() []customSDKVariant {
	return []customSDKVariant{
		{
			name: "native", itemID: "ctc_vendor", path: "/v1/responses",
			stream:    customNativeSSE,
			collected: `{"id":"resp_native","status":"completed","output":[` + customOutputItem + `]}`,
			followup:  `{"id":"resp_follow","status":"completed","output":[{"type":"message","id":"msg_follow","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`,
			backend: func(url string, client *http.Client) execbackend.Backend {
				return native.New(native.Config{BaseURL: url, APIKey: "sk-test", HTTPClient: client})
			},
		},
		{
			name: "chat", itemID: "ctc_call_original", path: "/v1/chat/completions",
			stream:    customChatSSE,
			collected: `{"id":"chatcmpl_up","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_original","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"hello\\nworld\"}"}}]}}]}`,
			followup:  `{"id":"chatcmpl_follow","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`,
			backend: func(url string, client *http.Client) execbackend.Backend {
				return chat.New(chat.Config{BaseURL: url, APIKey: "sk-test", HTTPClient: client})
			},
		},
	}
}

// https://developers.openai.com/api/reference/resources/responses/methods/create
// Custom tool declaration, output item, and previous_response_id input replay.
func TestSDKCustomToolContinuationOnStandardMount(t *testing.T) {
	for _, variant := range customSDKVariants() {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", variant.name, streaming), func(t *testing.T) {
				t.Parallel()
				requests := make(chan []byte, 3)
				var count atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != variant.path {
						t.Errorf("upstream path = %s, want %s", r.URL.Path, variant.path)
						http.NotFound(w, r)
						return
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("upstream request read: %v", err)
						http.Error(w, "read request", http.StatusBadRequest)
						return
					}
					requests <- body
					turn := count.Add(1)
					if turn == 1 && streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, variant.stream)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if turn == 1 {
						_, _ = io.WriteString(w, variant.collected)
						return
					}
					_, _ = io.WriteString(w, variant.followup)
				}))
				t.Cleanup(upstream.Close)
				client := customSDKClient(t, variant.backend(upstream.URL+"/v1", upstream.Client()))
				first := responses.ResponseNewParams{
					Model: "gpt-4o-mini", Store: openai.Bool(true),
					Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Provide rewrite input")},
					Tools: []responses.ToolUnionParam{{OfCustom: &responses.CustomToolParam{
						Name: "apply_patch", Format: shared.CustomToolInputFormatParamOfGrammar("start: \"hello\"", "lark"),
					}}},
				}
				response := runCustomSDKFirstTurn(t, client, first, variant, streaming)
				checkCustomSDKRequest(t, <-requests, variant.name, false)

				output := responses.ResponseInputItemParamOfCustomToolCallOutput("call_original", "\"ready\"")
				output.OfCustomToolCallOutput.ID = param.NewOpt("cto_client")
				follow, err := client.Responses.New(t.Context(), responses.ResponseNewParams{
					Model: "gpt-4o-mini", PreviousResponseID: openai.String(response.ID),
					Input: responses.ResponseNewParamsInputUnion{OfInputItemList: []responses.ResponseInputItemUnionParam{output}},
				})
				require.NoError(t, err)
				require.Equal(t, "done", follow.OutputText())
				checkCustomSDKRequest(t, <-requests, variant.name, true)
				require.EqualValues(t, 2, count.Load())
			})
		}
	}
}

func customSDKClient(t *testing.T, be execbackend.Backend, configure ...func(*runtime.Executor)) openai.Client {
	t.Helper()
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
	ex.Backends["stub"] = be
	for _, apply := range configure {
		apply(ex)
	}
	store := aipcont.NewMemoryStore()
	t.Cleanup(func() { _ = store.Close() })
	mux := http.NewServeMux()
	require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{
		Exec: ex, DefaultRoute: "stub:gpt-4o-mini", ContinuationStore: store,
	}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scoped := scope.WithScope(r.Context(), scope.PrincipalScopeView{
			TenantID: scope.Known("tenant"), PrincipalID: scope.Known("alice"), Origin: scope.OriginClient,
		})
		mux.ServeHTTP(w, r.WithContext(scoped))
	}))
	t.Cleanup(server.Close)
	return openai.NewClient(option.WithAPIKey("sk-test"), option.WithBaseURL(server.URL+"/v1/"), option.WithHTTPClient(server.Client()), option.WithMaxRetries(0))
}

func runCustomSDKFirstTurn(t *testing.T, client openai.Client, p responses.ResponseNewParams, v customSDKVariant, streaming bool) *responses.Response {
	t.Helper()
	var finished *responses.Response
	if !streaming {
		var err error
		finished, err = client.Responses.New(t.Context(), p)
		require.NoError(t, err)
	} else {
		stream := client.Responses.NewStreaming(t.Context(), p)
		defer func() { _ = stream.Close() }()
		var deltas strings.Builder
		var added, done int
		for stream.Next() {
			e := stream.Current()
			switch e.Type {
			case "response.output_item.added":
				call := e.Item.AsCustomToolCall()
				require.Equal(t, v.itemID, call.ID)
				require.Equal(t, "call_original", call.CallID)
				added++
			case "response.custom_tool_call_input.delta":
				require.Equal(t, v.itemID, e.ItemID)
				deltas.WriteString(e.Delta)
			case "response.custom_tool_call_input.done":
				d := e.AsResponseCustomToolCallInputDone()
				require.Equal(t, v.itemID, d.ItemID)
				require.Equal(t, "hello\nworld", d.Input)
				done++
			case "response.completed":
				r := e.Response
				finished = &r
			case "error", "response.failed":
				t.Fatalf("unexpected Responses event %s: %s", e.Type, e.RawJSON())
			}
		}
		require.NoError(t, stream.Err())
		require.Equal(t, 1, added)
		require.Equal(t, 1, done)
		require.Equal(t, "hello\nworld", deltas.String())
	}
	require.NotNil(t, finished)
	require.NotEmpty(t, finished.ID)
	require.Len(t, finished.Output, 1)
	require.Equal(t, "custom_tool_call", finished.Output[0].Type)
	call := finished.Output[0].AsCustomToolCall()
	require.Equal(t, v.itemID, call.ID)
	require.Equal(t, "call_original", call.CallID)
	require.Equal(t, "apply_patch", call.Name)
	require.Equal(t, "hello\nworld", call.Input)
	return finished
}

func checkCustomSDKRequest(t *testing.T, body []byte, protocol string, followup bool) {
	t.Helper()
	var wire struct {
		Tools    []json.RawMessage
		Input    []json.RawMessage
		Messages []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(body, &wire))
	switch {
	case protocol == "native" && !followup:
		require.Len(t, wire.Tools, 1)
		require.JSONEq(t, `{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: \"hello\""}}`, string(wire.Tools[0]))
	case protocol == "native":
		require.Len(t, wire.Input, 3)
		require.JSONEq(t, `{"type":"custom_tool_call","id":"ctc_vendor","call_id":"call_original","name":"apply_patch","input":"hello\nworld"}`, string(wire.Input[1]))
		require.JSONEq(t, `{"type":"custom_tool_call_output","id":"cto_client","call_id":"call_original","output":"\"ready\""}`, string(wire.Input[2]))
	case !followup:
		require.Len(t, wire.Tools, 1)
		require.JSONEq(t, `{"type":"function","function":{"name":"apply_patch","strict":true,"parameters":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}}}`, string(wire.Tools[0]))
	default:
		require.Len(t, wire.Messages, 3)
		require.JSONEq(t, `{"role":"assistant","content":null,"tool_calls":[{"id":"call_original","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"hello\\nworld\"}"}}]}`, string(wire.Messages[1]))
		require.JSONEq(t, `{"role":"tool","tool_call_id":"call_original","content":"\"ready\""}`, string(wire.Messages[2]))
	}
}

type customSDKTransport func(*http.Request) (*http.Response, error)

func (f customSDKTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// https://developers.openai.com/api/reference/resources/responses/methods/create (store, CustomToolCall and CustomToolCallOutput)
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create (store)
// Codex sends a stateless first turn and replays the returned call with its output.
func TestSDKCustomToolStatelessReplayOnStandardMount(t *testing.T) {
	for _, v := range customSDKVariants() {
		testSDKCustomToolStatelessReplay(t, v, false, customResultFixture{})
		if v.name == "chat" {
			testSDKCustomToolStatelessReplay(t, v, true, customResultFixture{})
			for _, result := range []customResultFixture{
				{
					name:      "text-parts",
					responses: `[{"type":"input_text","text":"first"},{"type":"input_text","text":"second\nline"}]`,
					chat:      `[{"type":"text","text":"first"},{"type":"text","text":"second\nline"}]`,
				},
				{name: "image-result", responses: `[{"type":"input_image","image_url":"https://example.test/image.png","detail":"auto"}]`},
				{name: "file-result", responses: `[{"type":"input_file","file_url":"https://example.test/document.pdf"}]`},
			} {
				testSDKCustomToolStatelessReplay(t, v, false, result)
			}
		}
	}
}

type customResultFixture struct {
	name, responses, chat string
}

func testSDKCustomToolStatelessReplay(t *testing.T, v customSDKVariant, compatible bool, result customResultFixture) {
	t.Helper()
	name := v.name
	if compatible {
		name += "-compatible"
	}
	if result.name != "" {
		name += "-" + result.name
	}
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		requests := make(chan []byte, 2)
		var count atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream: %v", err)
				http.Error(w, "upstream read", http.StatusBadRequest)
				return
			}
			requirePath := v.path
			if r.URL.Path != requirePath {
				t.Errorf("upstream path = %q, want %q", r.URL.Path, requirePath)
			}
			requests <- body
			w.Header().Set("Content-Type", "application/json")
			if count.Add(1) == 1 {
				_, _ = io.WriteString(w, v.collected)
				return
			}
			_, _ = io.WriteString(w, v.followup)
		}))
		t.Cleanup(upstream.Close)
		baseURL, clientHTTP := upstream.URL+"/v1", upstream.Client()
		if v.name == "chat" && !compatible {
			loopback, err := url.Parse(upstream.URL)
			require.NoError(t, err)
			baseURL = chat.DefaultBaseURL
			clientHTTP = &http.Client{Transport: customSDKTransport(func(r *http.Request) (*http.Response, error) {
				out := r.Clone(r.Context())
				out.URL.Scheme = loopback.Scheme
				out.URL.Host = loopback.Host
				out.Host = loopback.Host
				return upstream.Client().Transport.RoundTrip(out)
			})}
		}
		client := customSDKClient(t, v.backend(baseURL, clientHTTP))
		first := responses.ResponseNewParams{
			Model: "gpt-4o-mini", Store: openai.Bool(false),
			Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("Provide patch input")},
			Tools: []responses.ToolUnionParam{{OfCustom: &responses.CustomToolParam{
				Name: "apply_patch", Format: shared.CustomToolInputFormatParamOfGrammar("start: \"hello\"", "lark"),
			}}},
		}
		if compatible {
			_, err := client.Responses.New(t.Context(), first)
			var apiErr *openai.Error
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Zero(t, count.Load())
			return
		}
		response := runCustomSDKFirstTurn(t, client, first, v, false)
		firstWire := <-requests
		checkCustomSDKRequest(t, firstWire, v.name, false)
		assertExplicitStoreOptOut(t, firstWire)

		first.PreviousResponseID = openai.String(response.ID)
		_, err := client.Responses.New(t.Context(), first)
		var missing *openai.Error
		require.ErrorAs(t, err, &missing)
		require.Equal(t, "previous_response_not_found", missing.Code)
		require.EqualValues(t, 1, count.Load())
		first.PreviousResponseID = param.Opt[string]{}

		output := responses.ResponseInputItemParamOfCustomToolCallOutput("call_original", "\"ready\"")
		if result.responses != "" {
			output.OfCustomToolCallOutput.Output = param.Override[responses.ResponseCustomToolCallOutputOutputUnionParam](json.RawMessage(result.responses))
		}
		output.OfCustomToolCallOutput.ID = param.NewOpt("cto_client")
		history := response.Output[0].AsCustomToolCall().ToParam()
		first.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: []responses.ResponseInputItemUnionParam{
			{OfMessage: &responses.EasyInputMessageParam{
				Role: "user", Content: responses.EasyInputMessageContentUnionParam{OfString: openai.String("Provide patch input")},
			}},
			{OfCustomToolCall: &history},
			output,
		}}
		follow, err := client.Responses.New(t.Context(), first)
		if result.responses != "" && result.chat == "" {
			var apiErr *openai.Error
			require.ErrorAs(t, err, &apiErr)
			require.EqualValues(t, 1, count.Load(), "unsupported media reached Chat")
			return
		}
		require.NoError(t, err)
		require.Equal(t, "done", follow.OutputText())
		secondWire := <-requests
		if result.chat == "" {
			checkCustomSDKRequest(t, secondWire, v.name, true)
		} else {
			requireChatCustomToolTextResult(t, secondWire, result.chat)
		}
		assertExplicitStoreOptOut(t, secondWire)
		require.EqualValues(t, 2, count.Load())
	})
}

func requireChatCustomToolTextResult(t *testing.T, wire []byte, content string) {
	t.Helper()
	var sent struct{ Messages []json.RawMessage }
	require.NoError(t, json.Unmarshal(wire, &sent))
	require.Len(t, sent.Messages, 3)
	require.JSONEq(t, `{"role":"assistant","content":null,"tool_calls":[{"id":"call_original","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"hello\\nworld\"}"}}]}`, string(sent.Messages[1]))
	require.JSONEq(t, `{"role":"tool","tool_call_id":"call_original","content":`+content+`}`, string(sent.Messages[2]))
}

func assertExplicitStoreOptOut(t *testing.T, wire []byte) {
	t.Helper()
	var body struct{ Store *bool }
	require.NoError(t, json.Unmarshal(wire, &body))
	require.NotNil(t, body.Store)
	require.False(t, *body.Store)
}

// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// Malformed function arguments cannot be reinterpreted as custom input.
// https://developers.openai.com/api/reference/resources/responses/streaming-events
// Errors terminate the SSE response without a completed custom tool item.
func TestSDKCustomToolMalformedProjectionSurfacesError(t *testing.T) {
	for _, priorText := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior_text=%t", priorText), func(t *testing.T) {
			streaming := strings.Replace(customChatSSE, `{\"input\":\"hello`, `{\"unexpected\":\"hello`, 1)
			require.NotEqual(t, customChatSSE, streaming)
			if priorText {
				streaming = `data: {"id":"chatcmpl_up","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":"before error"}}]}` + "\n\n" + streaming
			}
			var attempts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, streaming)
			}))
			t.Cleanup(upstream.Close)
			v := customSDKVariants()[1]
			client := customSDKClient(t, v.backend(upstream.URL+"/v1", upstream.Client()))
			p := responses.ResponseNewParams{
				Model: "gpt-4o-mini",
				Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("patch")},
				Tools: []responses.ToolUnionParam{{OfCustom: &responses.CustomToolParam{Name: "apply_patch"}}},
			}
			result := client.Responses.NewStreaming(t.Context(), p)
			defer func() { _ = result.Close() }()
			sawFailure, sawText := false, false
			for result.Next() {
				e := result.Current()
				switch e.Type {
				case "error", "response.failed":
					sawFailure = true
				case "response.output_text.delta":
					require.Equal(t, "before error", e.Delta)
					sawText = true
				case "response.output_item.added":
					require.NotEqual(t, "custom_tool_call", e.Item.Type)
				case "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.completed":
					t.Fatalf("invalid wrapper yielded %s", e.Type)
				}
			}
			require.True(t, sawFailure || result.Err() != nil, "provider wrapper failure was silently discarded")
			require.Equal(t, priorText, sawText)
			require.EqualValues(t, 1, attempts.Load())
		})
	}
}
