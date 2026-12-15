package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connectors/opencode/internal/catalog"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	streamingTimeoutClientTimeout = 300 * time.Millisecond
	streamingTimeoutDripInterval  = 70 * time.Millisecond
	streamingTimeoutDripFrames    = 12
)

func streamingTimeoutCall(streaming bool) aipapi.Call {
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			ID:      "m1",
			Status:  aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
	}
	if streaming {
		call.Invocation.DeliveryMode = aipapi.DeliveryModeStreaming
		call.Invocation.TransportMode = aipapi.TransportModeStreaming
	}
	return call
}

func streamingTimeoutCallWithModes(delivery aipapi.DeliveryMode, transport aipapi.TransportMode) aipapi.Call {
	call := streamingTimeoutCall(false)
	call.Invocation.DeliveryMode = delivery
	call.Invocation.TransportMode = transport
	return call
}

func streamingTimeoutDripServer(t *testing.T, frame string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for range streamingTimeoutDripFrames {
			_, _ = fmt.Fprint(w, frame)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(streamingTimeoutDripInterval)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func streamingTimeoutSlowJSONServer(t *testing.T, first, second string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, first)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(700 * time.Millisecond)
		_, _ = io.WriteString(w, second)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func recvAllEvents(t *testing.T, stream aipapi.ManagedEventStream) (int, time.Duration, error) {
	t.Helper()
	start := time.Now()
	n := 0
	for {
		_, err := stream.Recv(context.Background())
		if err != nil {
			return n, time.Since(start), err
		}
		n++
		if n > 500 {
			t.Fatalf("stream produced more than 500 events")
		}
	}
}

func assertOpenAIStreamSurvivesClientTimeout(t *testing.T, stream aipapi.ManagedEventStream) {
	t.Helper()
	defer func() { _ = stream.Close() }()
	start := time.Now()
	text := 0
	for {
		ev, err := stream.Recv(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream died before EOF: textEvents=%d elapsed=%v err=%v", text, time.Since(start), err)
		}
		if ev.Kind == aipapi.EventTextDelta {
			text++
		}
		if text > streamingTimeoutDripFrames {
			t.Fatalf("stream produced more than %d text events", streamingTimeoutDripFrames)
		}
	}
	elapsed := time.Since(start)
	if text != streamingTimeoutDripFrames {
		t.Fatalf("textEvents=%d want %d (elapsed=%v)", text, streamingTimeoutDripFrames, elapsed)
	}
	if elapsed < streamingTimeoutDripFrames*streamingTimeoutDripInterval {
		t.Fatalf("stream ended too fast: elapsed=%v", elapsed)
	}
}

func assertRouterOpenBoundedByClientTimeout(t *testing.T, router *Router, call aipapi.Call, resolved catalog.ResolvedModel) {
	t.Helper()
	start := time.Now()
	stream, err := router.Open(context.Background(), call, resolved)
	elapsed := time.Since(start)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil {
		t.Fatal("call survived the whole-body client timeout")
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("call was not bounded by client timeout: elapsed=%v err=%v", elapsed, err)
	}
	if !strings.Contains(err.Error(), "Timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("error not timeout-shaped: %v", err)
	}
}

func assertStreamSurvivesClientTimeout(t *testing.T, stream aipapi.ManagedEventStream) {
	t.Helper()
	defer func() { _ = stream.Close() }()
	n, elapsed, err := recvAllEvents(t, stream)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream died before EOF: events=%d elapsed=%v err=%v", n, elapsed, err)
	}
	if n != streamingTimeoutDripFrames {
		t.Fatalf("events=%d want %d (elapsed=%v)", n, streamingTimeoutDripFrames, elapsed)
	}
	if elapsed < streamingTimeoutDripFrames*streamingTimeoutDripInterval {
		t.Fatalf("stream ended too fast: elapsed=%v err=%v", elapsed, err)
	}
}

func TestRouterAnthropicStreamingSurvivesClientTimeout(t *testing.T) {
	t.Parallel()

	frame := `data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":1,"output_tokens":0}}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}` + "\n\n"
	srv := streamingTimeoutDripServer(t, frame)
	timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
	router := NewRouter(catalog.BackendGo, srv.URL, "k", timed)
	resolved := catalog.ResolvedModel{
		WireModel: "model-x",
		Flavor:    catalog.FlavorAnthropicMessages,
		Entry:     catalog.ModelEntry{Endpoint: srv.URL},
	}
	stream, err := router.Open(context.Background(), streamingTimeoutCall(true), resolved)
	if err != nil {
		t.Fatal(err)
	}
	assertStreamSurvivesClientTimeout(t, stream)
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}

func TestRouterGeminiStreamingSurvivesClientTimeout(t *testing.T) {
	t.Parallel()

	frame := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]}}]}` + "\n\n"
	srv := streamingTimeoutDripServer(t, frame)
	timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
	router := NewRouter(catalog.BackendZen, srv.URL, "k", timed)
	resolved := catalog.ResolvedModel{
		WireModel: "model-x",
		Flavor:    catalog.FlavorGoogleGemini,
		Entry:     catalog.ModelEntry{Endpoint: srv.URL},
	}
	stream, err := router.Open(context.Background(), streamingTimeoutCall(true), resolved)
	if err != nil {
		t.Fatal(err)
	}
	assertStreamSurvivesClientTimeout(t, stream)
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}

func TestStreamingHTTPClientSharesTransportAndClearsOnlyTimeout(t *testing.T) {
	t.Parallel()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	redirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	base := &http.Client{Transport: transport, Jar: jar, CheckRedirect: redirect, Timeout: 42 * time.Second}

	view := streamingHTTPClient(base)
	if view == nil || view == base {
		t.Fatal("streamingHTTPClient must return a distinct clone")
	}
	if view.Timeout != 0 {
		t.Fatalf("clone timeout=%v want 0", view.Timeout)
	}
	if view.Transport != transport || view.Jar != jar {
		t.Fatal("clone must share Transport and Jar")
	}
	if view.CheckRedirect == nil || view.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("clone must share CheckRedirect")
	}
	if base.Timeout != 42*time.Second {
		t.Fatalf("caller client mutated: timeout=%v", base.Timeout)
	}
	if got := streamingHTTPClient(nil); got != nil {
		t.Fatalf("nil client = %v, want nil", got)
	}
	zero := &http.Client{}
	if got := streamingHTTPClient(zero); got != zero {
		t.Fatal("zero-timeout client must pass through unchanged")
	}
}

func TestRouterNonStreamingRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := streamingTimeoutSlowJSONServer(t, `{"content":[{"type":"text","text":"`, `x"}]}`)
	timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
	router := NewRouter(catalog.BackendGo, srv.URL, "k", timed)
	resolved := catalog.ResolvedModel{
		WireModel: "model-x",
		Flavor:    catalog.FlavorAnthropicMessages,
		Entry:     catalog.ModelEntry{Endpoint: srv.URL},
	}
	assertRouterOpenBoundedByClientTimeout(t, router, streamingTimeoutCall(false), resolved)
}

func TestRouterOpenAIStreamingSurvivesClientTimeout(t *testing.T) {
	t.Parallel()

	chatFrame := `data: {"id":"chatcmpl-x","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}` + "\n\n"
	responsesFrame := `data: {"type":"response.output_text.delta","delta":"x"}` + "\n\n"
	explicit := streamingTimeoutCallWithModes(aipapi.DeliveryModeStreaming, aipapi.TransportModeStreaming)
	zeroMode := streamingTimeoutCallWithModes("", "")
	tests := []struct {
		name   string
		flavor catalog.Flavor
		frame  string
		call   aipapi.Call
	}{
		{"chat explicit streaming", catalog.FlavorOpenAIChat, chatFrame, explicit},
		{"chat zero-mode", catalog.FlavorOpenAIChat, chatFrame, zeroMode},
		{"responses explicit streaming", catalog.FlavorOpenAIResponses, responsesFrame, explicit},
		{"responses zero-mode", catalog.FlavorOpenAIResponses, responsesFrame, zeroMode},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := streamingTimeoutDripServer(t, tc.frame)
			timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
			router := NewRouter(catalog.BackendGo, srv.URL, "k", timed)
			resolved := catalog.ResolvedModel{
				WireModel: "model-x",
				Flavor:    tc.flavor,
				Entry:     catalog.ModelEntry{Endpoint: srv.URL},
			}
			stream, err := router.Open(context.Background(), tc.call, resolved)
			if err != nil {
				t.Fatal(err)
			}
			assertOpenAIStreamSurvivesClientTimeout(t, stream)
			if timed.Timeout != streamingTimeoutClientTimeout {
				t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
			}
		})
	}
}

func TestRouterOpenAIContradictoryModesRemainBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		flavor catalog.Flavor
		first  string
		second string
		call   aipapi.Call
	}{
		{
			"chat streaming delivery non-streaming transport", catalog.FlavorOpenAIChat,
			`{"id":"chatcmpl-x","choices":[{"message":{"role":"assistant","content":"`, `x"}}]}`,
			streamingTimeoutCallWithModes(aipapi.DeliveryModeStreaming, aipapi.TransportModeNonStreaming),
		},
		{
			"chat non-streaming delivery streaming transport", catalog.FlavorOpenAIChat,
			`{"id":"chatcmpl-x","choices":[{"message":{"role":"assistant","content":"`, `x"}}]}`,
			streamingTimeoutCallWithModes(aipapi.DeliveryModeNonStreaming, aipapi.TransportModeStreaming),
		},
		{
			"responses streaming delivery non-streaming transport", catalog.FlavorOpenAIResponses,
			`{"id":"resp-x","output":[{"content":[{"type":"output_text","text":"`, `x"}]}]}`,
			streamingTimeoutCallWithModes(aipapi.DeliveryModeStreaming, aipapi.TransportModeNonStreaming),
		},
		{
			"responses non-streaming delivery streaming transport", catalog.FlavorOpenAIResponses,
			`{"id":"resp-x","output":[{"content":[{"type":"output_text","text":"`, `x"}]}]}`,
			streamingTimeoutCallWithModes(aipapi.DeliveryModeNonStreaming, aipapi.TransportModeStreaming),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := streamingTimeoutSlowJSONServer(t, tc.first, tc.second)
			timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
			router := NewRouter(catalog.BackendGo, srv.URL, "k", timed)
			resolved := catalog.ResolvedModel{
				WireModel: "model-x",
				Flavor:    tc.flavor,
				Entry:     catalog.ModelEntry{Endpoint: srv.URL},
			}
			assertRouterOpenBoundedByClientTimeout(t, router, tc.call, resolved)
			if timed.Timeout != streamingTimeoutClientTimeout {
				t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
			}
		})
	}
}

func TestRouterAnthropicZeroModeRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := streamingTimeoutSlowJSONServer(t, `{"content":[{"type":"text","text":"`, `x"}]}`)
	timed := &http.Client{Timeout: streamingTimeoutClientTimeout}
	router := NewRouter(catalog.BackendGo, srv.URL, "k", timed)
	resolved := catalog.ResolvedModel{
		WireModel: "model-x",
		Flavor:    catalog.FlavorAnthropicMessages,
		Entry:     catalog.ModelEntry{Endpoint: srv.URL},
	}
	assertRouterOpenBoundedByClientTimeout(t, router, streamingTimeoutCallWithModes("", ""), resolved)
}
