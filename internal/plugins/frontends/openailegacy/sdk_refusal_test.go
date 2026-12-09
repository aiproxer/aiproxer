package openailegacy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/stretchr/testify/require"
)

// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// ChatCompletionAssistantMessageParam refusal and ChatCompletionContentPartRefusal.
func TestSDKChatAssistantRefusalHistory(t *testing.T) {
	for _, tc := range []struct {
		name, assistant string
		compatible      bool
	}{
		{"top level", `{"role":"assistant","content":null,"refusal":"  cannot provide that\n"}`, false},
		{"content part", `{"role":"assistant","content":[{"type":"refusal","refusal":"  cannot provide that\n"}]}`, false},
		{"top level with text array", `{"role":"assistant","content":[{"type":"text","text":"First"},{"type":"text","text":" \n "},{"type":"text","text":" second"}],"refusal":"cannot provide more"}`, false},
		{"compatible Chat backend", `{"role":"assistant","content":[{"type":"refusal","refusal":"cannot provide that"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("upstream read: %v", err)
					http.Error(w, "read", http.StatusBadRequest)
					return
				}
				if r.URL.Path != "/v1/chat/completions" {
					t.Errorf("unexpected upstream path %q", r.URL.Path)
				}
				requests <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl_ok","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"continued"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(upstream.Close)
			ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
			if tc.compatible {
				ex.Backends["stub"] = openaicompat.NewBackend(openaicompat.BackendSpec{
					ID: "stub", Flavor: openaicompat.FlavorChat, BaseURL: upstream.URL + "/v1", APIKey: "sk-test", HTTPClient: upstream.Client(),
				})
			} else {
				ex.Backends["stub"] = backend.New(backend.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test", HTTPClient: upstream.Client()})
			}
			mux := http.NewServeMux()
			require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{Exec: ex, DefaultRoute: "stub:gpt-4o-mini"}))
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			client := openai.NewClient(option.WithAPIKey("sk-test"), option.WithBaseURL(server.URL+"/v1/"), option.WithHTTPClient(server.Client()), option.WithMaxRetries(0))
			res, err := client.Chat.Completions.New(t.Context(), openai.ChatCompletionNewParams{
				Model: "gpt-4o-mini",
				Messages: []openai.ChatCompletionMessageParamUnion{
					openai.UserMessage("question"),
					param.Override[openai.ChatCompletionMessageParamUnion](json.RawMessage(tc.assistant)),
					openai.UserMessage("follow-up"),
				},
			})
			require.NoError(t, err)
			require.Equal(t, "continued", res.Choices[0].Message.Content)
			var sent struct{ Messages []json.RawMessage }
			require.NoError(t, json.Unmarshal(<-requests, &sent))
			require.Len(t, sent.Messages, 3)
			require.JSONEq(t, `{"role":"user","content":"question"}`, string(sent.Messages[0]))
			require.JSONEq(t, tc.assistant, string(sent.Messages[1]))
			require.JSONEq(t, `{"role":"user","content":"follow-up"}`, string(sent.Messages[2]))
		})
	}
}

// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// Assistant history uses a typed refusal and one refusal part as the content array.
func TestSDKChatAssistantRefusalHistoryRejectsIncompatibleOrMalformed(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		opened.Add(1)
		http.Error(w, "received unexpected request", http.StatusBadRequest)
	}))
	t.Cleanup(upstream.Close)
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
	ex.Backends["stub"] = openaicompat.NewBackend(openaicompat.BackendSpec{
		ID: "stub", Flavor: openaicompat.FlavorResponses, BaseURL: upstream.URL + "/v1", APIKey: "sk-test", HTTPClient: upstream.Client(),
		ResolveFlavor: func(aipapi.Call) openaicompat.Flavor { return openaicompat.FlavorResponses },
	})
	mux := http.NewServeMux()
	require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{Exec: ex, DefaultRoute: "stub:gpt-4o-mini"}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := openai.NewClient(option.WithAPIKey("sk-test"), option.WithBaseURL(server.URL+"/v1/"), option.WithHTTPClient(server.Client()), option.WithMaxRetries(0))
	for _, tc := range []struct{ name, message, want string }{
		{"incompatible target", `{"role":"assistant","content":null,"refusal":"private refusal"}`, "assistant_refusal"},
		{"malformed refusal", `{"role":"assistant","content":null,"refusal":{"example":"private refusal"}}`, "refusal must be a string"},
		{"malformed part", `{"role":"assistant","content":[{"type":"refusal","refusal":{"example":"private refusal"}}]}`, "content.refusal must be a string"},
		{"mixed content", `{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"refusal","refusal":"private refusal"}]}`, "assistant content must contain text parts or one refusal part"},
		{"wrong role", `{"role":"user","content":[{"type":"refusal","refusal":"private refusal"}]}`, "content.refusal is only supported on assistant messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := opened.Load()
			_, err := client.Chat.Completions.New(t.Context(), openai.ChatCompletionNewParams{
				Model: "gpt-4o-mini",
				Messages: []openai.ChatCompletionMessageParamUnion{
					openai.UserMessage("question"),
					param.Override[openai.ChatCompletionMessageParamUnion](json.RawMessage(tc.message)),
					openai.UserMessage("follow-up"),
				},
			})
			var apiErr *openai.Error
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Contains(t, apiErr.Message, tc.want)
			require.NotContains(t, apiErr.Message, "private refusal")
			require.Equal(t, before, opened.Load(), "refused request reached upstream")
		})
	}
}
