package openaicompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func compatTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

func dripCompatChatServer(t *testing.T, gap time.Duration) *httptest.Server {
	t.Helper()
	chunk := func(text string) string {
		return `data: {"id":"chatcmpl-drip","object":"chat.completion.chunk","created":1715620000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"` +
			text + `"},"finish_reason":null}]}` + "\n\n"
	}
	chunks := []string{
		chunk("a"),
		chunk("b"),
		`data: {"id":"chatcmpl-drip","object":"chat.completion.chunk","created":1715620000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i, c := range chunks {
			if i > 0 {
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, c)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The compatible backend builds one SDK client per attempt for both modes;
// its streaming execution must drop Client.Timeout while the shared client
// (also used for inventory) keeps it (#3042). This is the construction path
// the capacity harness SUT traverses (custom-openai-legacy-compatible).
func TestNewBackend_streamingChatOutlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripCompatChatServer(t, 150*time.Millisecond)
	spec := validBackendSpec(srv.URL)
	spec.HTTPClient = compatTimeoutClient(80 * time.Millisecond)
	be := NewBackend(spec)

	call := invokeTestCall()
	call.Invocation.TransportMode = aipapi.TransportModeStreaming
	es, err := be.Open(context.Background(), call, invokeTestCandidate("gpt-test"))
	if err != nil {
		t.Fatal(err)
	}
	events := drainInvokeEvents(t, es)
	if !hasTextDelta(events, "a") || !hasTextDelta(events, "b") {
		t.Fatalf("expected drip deltas a and b, got %+v", events)
	}
}

// Empty TransportMode is the legacy default and maps to streaming
// (invoke.go), so it must take the same timeout-free streaming client as
// the explicit streaming mode; a condition narrowed to
// TransportModeStreaming would silently re-expose the empty-mode path.
func TestNewBackend_emptyModeChatOutlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripCompatChatServer(t, 150*time.Millisecond)
	spec := validBackendSpec(srv.URL)
	spec.HTTPClient = compatTimeoutClient(80 * time.Millisecond)
	be := NewBackend(spec)

	call := invokeTestCall()
	if call.Invocation.TransportMode != "" {
		t.Fatalf("fixture must leave TransportMode empty, got %q", call.Invocation.TransportMode)
	}
	es, err := be.Open(context.Background(), call, invokeTestCandidate("gpt-test"))
	if err != nil {
		t.Fatal(err)
	}
	events := drainInvokeEvents(t, es)
	if !hasTextDelta(events, "a") || !hasTextDelta(events, "b") {
		t.Fatalf("expected drip deltas a and b, got %+v", events)
	}
}

// The non-streaming counterpart must keep the whole-body Client.Timeout:
// dropping it unconditionally would remove the only bound on a stalled
// non-streaming body read (#3042 Done criterion for this seam).
func TestNewBackend_nonStreamingChatStillHonorsClientTimeout(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fl, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl-slow","object":"chat.completion","created":1715620000,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"slow"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	spec := validBackendSpec(srv.URL)
	spec.HTTPClient = compatTimeoutClient(80 * time.Millisecond)
	be := NewBackend(spec)

	call := invokeTestCall()
	call.Invocation.TransportMode = aipapi.TransportModeNonStreaming
	es, err := be.Open(context.Background(), call, invokeTestCandidate("gpt-test"))
	if err == nil {
		_ = es.Close()
		t.Fatal("non-streaming call unexpectedly succeeded past ClientTimeout; whole-body timeout protection must remain")
	}
}
