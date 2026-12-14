package openailegacy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

func TestLeanSSESource_ErrorFieldDoneAndInitErr(t *testing.T) {
	t.Parallel()
	// Mid-stream error payload becomes a StreamError and terminates.
	src := newLeanSSESource(io.NopCloser(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
			"data: {\"error\":{\"message\":\"boom\"}}\n\n")), nil)
	es := newChatStream(src, 16, nil, false)
	var sawText bool
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			// provideranswer rewraps the StreamError into its generic
			// upstream-failure shape; assert termination, not SDK text.
			if err == io.EOF {
				t.Fatal("recv EOF, want stream error")
			}
			break
		}
		if ev.Kind == aipapi.EventTextDelta {
			sawText = true
		}
	}
	if !sawText {
		t.Fatal("text delta before error not delivered")
	}
	_ = es.Close()

	// [DONE] terminates cleanly with a terminal event.
	src = newLeanSSESource(io.NopCloser(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n"+
			"data: [DONE]\n\n")), nil)
	es = newChatStream(src, 16, nil, false)
	sawTerminal := false
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			if err != io.EOF {
				t.Fatalf("recv err = %v, want EOF after DONE", err)
			}
			break
		}
		if ev.Kind == aipapi.EventResponseFinished {
			sawTerminal = true
		}
	}
	if !sawTerminal {
		t.Fatal("no terminal after DONE")
	}
	_ = es.Close()

	// Deferred init error surfaces on first Recv, wrapped like the SDK path.
	root := errors.New("root-init")
	es = newChatStream(newLeanSSESource(io.NopCloser(strings.NewReader("")), root), 0, nil, false)
	_, err := es.Recv(context.Background())
	if !errors.Is(err, root) || !strings.Contains(err.Error(), "openai-legacy: recv stream") {
		t.Fatalf("init err = %v, want wrapped root", err)
	}
	_ = es.Close()

	// Partial event at EOF (no blank-line dispatch) is dropped, as in ssestream.
	src = newLeanSSESource(io.NopCloser(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"lost\"}}]}\n")), nil)
	chunk, ok, err := src.next()
	if err != nil || ok {
		t.Fatalf("partial EOF event: ok=%v err=%v chunk=%+v", ok, err, chunk)
	}
}

// drainLeanChunks maps one SSE body through the lean source and collects the
// text/reasoning deltas plus the terminating Recv error (io.EOF on clean end).
func drainLeanChunks(t *testing.T, body string) (text, reasoning string, termErr error) {
	t.Helper()
	es := newChatStream(newLeanSSESource(io.NopCloser(strings.NewReader(body)), nil), 16, nil, false)
	defer func() { _ = es.Close() }()
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			return text, reasoning, err
		}
		switch ev.Kind {
		case aipapi.EventTextDelta:
			text += ev.Delta
		case aipapi.EventReasoningDelta:
			reasoning += ev.Delta
		}
	}
}

// Non-string vendor reasoning fields must not abort the stream: the pre-lean
// ExtraFields probe ignored them via a guarded string unmarshal.
func TestLeanSSESource_NonStringReasoningFieldDoesNotAbortStream(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		payload       string
		wantText      string
		wantReasoning string
	}{
		{
			name:     "structured reasoning object alongside content",
			payload:  `{"choices":[{"delta":{"reasoning":{"summary":"x"},"content":"hi"}}]}`,
			wantText: "hi",
		},
		{
			name:          "structured reasoning_content falls through to string reasoning",
			payload:       `{"choices":[{"delta":{"reasoning_content":{"summary":"x"},"reasoning":"think","content":"hi"}}]}`,
			wantText:      "hi",
			wantReasoning: "think",
		},
		{
			name:     "reasoning array alongside content",
			payload:  `{"choices":[{"delta":{"reasoning":["a","b"],"content":"hi"}}]}`,
			wantText: "hi",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text, reasoning, err := drainLeanChunks(t, "data: "+tc.payload+"\n\ndata: [DONE]\n\n")
			if err != io.EOF {
				t.Fatalf("terminating err = %v, want clean EOF", err)
			}
			if text != tc.wantText {
				t.Fatalf("text = %q, want %q", text, tc.wantText)
			}
			if reasoning != tc.wantReasoning {
				t.Fatalf("reasoning = %q, want %q", reasoning, tc.wantReasoning)
			}
		})
	}
}

// A nullable "error": null alongside valid choices is not a stream error.
func TestLeanSSESource_NullErrorFieldDoesNotAbortStream(t *testing.T) {
	t.Parallel()
	body := "data: {\"error\":null,\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	text, _, err := drainLeanChunks(t, body)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if text != "hi" {
		t.Fatalf("text = %q, want %q", text, "hi")
	}
}

// A string "error" payload terminates the stream as a StreamError, like an
// object error payload.
func TestLeanSSESource_StringErrorFieldTerminatesAsStreamError(t *testing.T) {
	t.Parallel()
	src := newLeanSSESource(io.NopCloser(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
			"data: {\"error\":\"boom\"}\n\n")), nil)
	if _, ok, err := src.next(); err != nil || !ok {
		t.Fatalf("first next: ok=%v err=%v, want chunk", ok, err)
	}
	_, ok, err := src.next()
	if ok {
		t.Fatal("error frame yielded a chunk")
	}
	if _, isStreamErr := errors.AsType[*ssestream.StreamError](err); !isStreamErr {
		t.Fatalf("err = %T %v, want *ssestream.StreamError", err, err)
	}
}

// An error frame whose sibling fields fail lean decoding still surfaces as a
// StreamError, matching ssestream's error-check-before-decode order.
func TestLeanSSESource_ErrorFieldWithMalformedSiblingTerminatesAsStreamError(t *testing.T) {
	t.Parallel()
	src := newLeanSSESource(io.NopCloser(strings.NewReader(
		"data: {\"error\":{\"message\":\"boom\"},\"choices\":\"nope\"}\n\n")), nil)
	_, ok, err := src.next()
	if ok {
		t.Fatal("error frame yielded a chunk")
	}
	if _, isStreamErr := errors.AsType[*ssestream.StreamError](err); !isStreamErr {
		t.Fatalf("err = %T %v, want *ssestream.StreamError", err, err)
	}
}

func drainEventText(t *testing.T, es aipapi.ManagedEventStream) string {
	t.Helper()
	defer func() { _ = es.Close() }()
	var text string
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			if err != io.EOF {
				t.Fatalf("recv: %v, want clean EOF", err)
			}
			return text
		}
		if ev.Kind == aipapi.EventTextDelta {
			text += ev.Delta
		}
	}
}

// capturedWireRequest records the observable HTTP wire shape produced by a
// streaming chat request so ExecuteChatStream can be diffed directly against
// the SDK's Chat.Completions.NewStreaming.
type capturedWireRequest struct {
	method      string
	path        string
	auth        string
	accept      string
	contentType string
	body        string
}

func captureChatStreamWire(t *testing.T, buildClient func(srv *httptest.Server) openai.Client, send func(cli openai.Client, params openai.ChatCompletionNewParams)) capturedWireRequest {
	t.Helper()
	var got capturedWireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = capturedWireRequest{
			method:      r.Method,
			path:        r.URL.Path,
			auth:        r.Header.Get("Authorization"),
			accept:      r.Header.Get("Accept"),
			contentType: r.Header.Get("Content-Type"),
			body:        string(body),
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	params := openai.ChatCompletionNewParams{
		Model:    "gpt-test",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hello")},
	}
	send(buildClient(srv), params)
	return got
}

func assertWireMatchesNewStreaming(t *testing.T, buildClient func(srv *httptest.Server) openai.Client, wantAuth string) {
	t.Helper()
	sdkReq := captureChatStreamWire(t, buildClient, func(cli openai.Client, params openai.ChatCompletionNewParams) {
		raw := cli.Chat.Completions.NewStreaming(context.Background(), params)
		for raw.Next() {
		}
		if err := raw.Err(); err != nil {
			t.Fatalf("sdk stream err = %v", err)
		}
		_ = raw.Close()
	})
	var leanText string
	leanReq := captureChatStreamWire(t, buildClient, func(cli openai.Client, params openai.ChatCompletionNewParams) {
		leanText = drainEventText(t, ExecuteChatStream(context.Background(), cli, params, 16))
	})
	if leanText != "hi" {
		t.Fatalf("text = %q, want %q", leanText, "hi")
	}
	if leanReq != sdkReq {
		t.Fatalf("ExecuteChatStream wire request mismatch vs SDK NewStreaming:\n lean = %+v\n  sdk = %+v", leanReq, sdkReq)
	}
	if leanReq.auth != wantAuth {
		t.Fatalf("Authorization = %q, want %q", leanReq.auth, wantAuth)
	}
	if !strings.Contains(leanReq.body, `"stream":true`) {
		t.Fatalf("request body %q missing stream flag", leanReq.body)
	}
}

// ExecuteChatStream must produce the exact same HTTP request shape on the wire
// as openai-go's Chat.Completions.NewStreaming, so future SDK bumps cannot
// silently diverge.
func TestExecuteChatStream_MatchesSDKNewStreamingOnWire(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		buildClient func(srv *httptest.Server) openai.Client
		wantAuth    string
	}{
		{
			name: "bearer api key",
			buildClient: func(srv *httptest.Server) openai.Client {
				return openaicred.NewClient(srv.URL, "sk-secret", srv.Client(), new(int))
			},
			wantAuth: "Bearer sk-secret",
		},
		{
			name: "custom authorization header override",
			buildClient: func(srv *httptest.Server) openai.Client {
				return openaicred.NewClientWithOptions(
					srv.URL,
					"sk-secret",
					srv.Client(),
					new(int),
					[]option.RequestOption{option.WithHeader("Authorization", "Custom tok")},
				)
			},
			wantAuth: "Custom tok",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertWireMatchesNewStreaming(t, tc.buildClient, tc.wantAuth)
		})
	}
}

// In compatible no-auth mode (empty apiSecret), ExecuteChatStream must match
// NewStreaming's bearer-only security and never fall back to an ambient
// OPENAI_ADMIN_KEY.
func TestExecuteChatStream_NoAuthMatchesSDKWithAmbientAdminKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_ADMIN_KEY", "sk-admin-should-not-leak")
	assertWireMatchesNewStreaming(t, func(srv *httptest.Server) openai.Client {
		return openaicred.NewClient(srv.URL, "", srv.Client(), new(int))
	}, "")
}

// ExecuteChatStream must not grow or write into the caller's options slice:
// the plugin shares one slice across credential-rotation attempts.
func TestExecuteChatStream_DoesNotMutateCallerOptions(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cli := openaicred.NewClient(srv.URL, "sk-secret", srv.Client(), new(int))
	params := openai.ChatCompletionNewParams{
		Model:    "gpt-test",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hello")},
	}
	opts := make([]option.RequestOption, 1, 4)
	opts[0] = option.WithHeader("X-Probe", "1")
	backing := opts[:cap(opts)]
	for range 2 {
		_ = drainEventText(t, ExecuteChatStream(context.Background(), cli, params, 16, opts...))
	}
	if len(opts) != 1 {
		t.Fatalf("len(opts) = %d, want 1", len(opts))
	}
	if backing[1] != nil {
		t.Fatal("caller options backing array mutated beyond len")
	}
}

// closeTrackingBody records whether the SSE body was closed.
type closeTrackingBody struct {
	r      io.Reader
	closed atomic.Bool
}

func (b *closeTrackingBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *closeTrackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// A chunk whose "usage" value fails the deferred CompletionUsage decode must
// terminate the stream like any other decode failure: no events from that
// chunk are delivered, the error carries the SDK-stream wrap, the body is
// closed, and the stream terminates without delivering queued partial events.
func TestLeanSSESource_MalformedUsageTerminatesBeforeChunkEvents(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		body     string
		wantText string
	}{
		{
			name:     "bad usage in first chunk",
			body:     "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":\"bad\"}\n\ndata: [DONE]\n\n",
			wantText: "",
		},
		{
			name: "bad usage in second chunk",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"lost\"}}],\"usage\":[]}\n\ndata: [DONE]\n\n",
			wantText: "hi",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := &closeTrackingBody{r: strings.NewReader(tc.body)}
			es := newChatStream(newLeanSSESource(body, nil), 16, nil, false)
			defer func() { _ = es.Close() }()
			var text string
			var termErr error
			for {
				ev, err := es.Recv(context.Background())
				if err != nil {
					termErr = err
					break
				}
				if ev.Kind == aipapi.EventTextDelta {
					text += ev.Delta
				}
			}
			if termErr == nil || termErr == io.EOF {
				t.Fatalf("terminating err = %v, want wrapped usage decode error", termErr)
			}
			if !strings.Contains(termErr.Error(), "openai-legacy: recv stream") {
				t.Fatalf("terminating err = %v, want openai-legacy recv-stream wrap", termErr)
			}
			if text != tc.wantText {
				t.Fatalf("text = %q, want %q (no events from the malformed-usage chunk)", text, tc.wantText)
			}
			if !body.closed.Load() {
				t.Fatal("body not closed after usage decode error")
			}
			// Post-error Recv must keep returning the terminal error rather
			// than fabricating a clean EventResponseFinished or delivering
			// further chunks, until Close turns subsequent Recv into io.EOF.
			for range 2 {
				ev, err := es.Recv(context.Background())
				if err == nil {
					t.Fatalf("Recv after usage decode error returned event %+v, want sticky error", ev)
				}
				if err == io.EOF {
					t.Fatal("Recv after usage decode error returned io.EOF before Close, want sticky error")
				}
				if err.Error() != termErr.Error() {
					t.Fatalf("sticky Recv err = %v, want %v", err, termErr)
				}
			}
			if text != tc.wantText {
				t.Fatalf("text after error = %q, want %q", text, tc.wantText)
			}
		})
	}
}

// Terminal source errors stay sticky on repeated Recv across every error kind
// (init error, mid-stream StreamError, mid-stream JSON decode error) and never
// synthesize a clean EventResponseFinished; Close switches subsequent Recv to EOF.
func TestLeanSSESource_ErrorsAreStickyAndNeverEmitTerminal(t *testing.T) {
	t.Parallel()
	initRoot := errors.New("root-init-sticky")
	cases := []struct {
		name     string
		source   func() *leanSSESource
		wantText string
	}{
		{
			name: "init error",
			source: func() *leanSSESource {
				return newLeanSSESource(io.NopCloser(strings.NewReader("")), initRoot)
			},
		},
		{
			name: "mid-stream StreamError after content",
			source: func() *leanSSESource {
				return newLeanSSESource(io.NopCloser(strings.NewReader(
					"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
						"data: {\"error\":{\"message\":\"boom\"}}\n\n")), nil)
			},
			wantText: "hi",
		},
		{
			name: "mid-stream malformed JSON after content",
			source: func() *leanSSESource {
				return newLeanSSESource(io.NopCloser(strings.NewReader(
					"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
						"data: {broken\n\n")), nil)
			},
			wantText: "hi",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			es := newChatStream(tc.source(), 16, nil, false)
			var text string
			var firstErr error
			for {
				ev, err := es.Recv(context.Background())
				if err != nil {
					firstErr = err
					break
				}
				if ev.Kind == aipapi.EventTextDelta {
					text += ev.Delta
				}
			}
			if firstErr == nil || firstErr == io.EOF {
				t.Fatalf("first terminating err = %v, want non-EOF error", firstErr)
			}
			if text != tc.wantText {
				t.Fatalf("text = %q, want %q", text, tc.wantText)
			}
			for range 2 {
				ev, err := es.Recv(context.Background())
				if err == nil {
					t.Fatalf("post-error Recv returned event %+v, want sticky error", ev)
				}
				if err == io.EOF {
					t.Fatal("post-error Recv returned io.EOF before Close, want sticky error")
				}
				if err.Error() != firstErr.Error() {
					t.Fatalf("post-error Recv err = %v, want %v", err, firstErr)
				}
			}
			if err := es.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := es.Recv(context.Background()); err != io.EOF {
				t.Fatalf("Recv after Close = %v, want io.EOF", err)
			}
		})
	}
}

// Chat Completions SSE frames do not synthesize Assistants API thread.* wrappers:
// a chunk payload carrying an event: thread.* name decodes normally.
func TestLeanSSESource_ThreadEventNameDecodesAsChatChunk(t *testing.T) {
	t.Parallel()
	body := "event: thread.message.delta\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	text, _, err := drainLeanChunks(t, body)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if text != "hi" {
		t.Fatalf("text = %q, want %q", text, "hi")
	}
}

func BenchmarkChatStreamLeanRecv(b *testing.B) {
	var body bytes.Buffer
	for range 32 {
		body.WriteString("data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello world, this is a delta\"},\"finish_reason\":null}]}\n\n")
	}
	body.WriteString("data: [DONE]\n\n")
	payload := body.Bytes()
	b.ReportAllocs()
	for b.Loop() {
		es := newChatStream(newLeanSSESource(io.NopCloser(bytes.NewReader(payload)), nil), 0, nil, false)
		for {
			_, err := es.Recv(b.Context())
			if err != nil {
				break
			}
		}
		_ = es.Close()
	}
}
