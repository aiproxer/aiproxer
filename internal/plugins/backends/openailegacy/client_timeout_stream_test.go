package openailegacy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func chatTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

func chatChunk(text string) string {
	return `data: {"id":"chatcmpl-drip","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"` +
		text + `"},"finish_reason":null}]}` + "\n\n"
}

const chatFinishChunk = `data: {"id":"chatcmpl-drip","object":"chat.completion.chunk","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"

func dripChatServer(t *testing.T, chunks []string, gap time.Duration) *httptest.Server {
	t.Helper()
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

func chatStreamCall() (aipapi.Call, routing.AttemptCandidate) {
	call := aipapi.Call{
		ID:    "drip",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "gpt-4o-mini"}, Key: "openai-legacy:gpt-4o-mini"}
	return call, cand
}

// A chat stream whose events keep arriving must outlive http.Client.Timeout:
// Client.Timeout covers the full body read, so the streaming execution path
// must not inherit it (#3042).
func TestStreamingChat_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripChatServer(t, []string{chatChunk("a"), chatChunk("b"), chatFinishChunk, "data: [DONE]\n\n"}, 150*time.Millisecond)
	be := backend.New(backend.Config{
		BaseURL:       srv.URL + "/v1",
		APIKey:        "sk-test",
		HTTPClient:    chatTimeoutClient(80 * time.Millisecond),
		SDKMaxRetries: new(int),
	})
	call, cand := chatStreamCall()
	es, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatal(err)
	}
	col, err := aipapi.Collect(context.Background(), es)
	if err != nil {
		t.Fatalf("collecting drip stream killed by client timeout: %v", err)
	}
	if got := col.Text.String(); got != "ab" {
		t.Fatalf("stream text: got %q, want %q", got, "ab")
	}
}

func TestNonStreamingChat_stillHonorsClientTimeout(t *testing.T) {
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
		_, _ = io.WriteString(w, `{"id":"chatcmpl-slow","object":"chat.completion","created":1715620000,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"slow"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	be := backend.New(backend.Config{
		BaseURL:       srv.URL + "/v1",
		APIKey:        "sk-test",
		HTTPClient:    chatTimeoutClient(80 * time.Millisecond),
		SDKMaxRetries: new(int),
	})
	call, cand := chatStreamCall()
	call.Invocation.TransportMode = aipapi.TransportModeNonStreaming
	es, err := be.Open(context.Background(), call, cand)
	if err == nil {
		_ = es.Close()
		t.Fatal("non-streaming call unexpectedly succeeded past ClientTimeout; whole-body timeout protection must remain")
	}
}

func TestStreamingChat_closeUnblocksRecv(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, chatChunk("a"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	be := backend.New(backend.Config{
		BaseURL:       srv.URL + "/v1",
		APIKey:        "sk-test",
		HTTPClient:    chatTimeoutClient(30 * time.Second),
		SDKMaxRetries: new(int),
	})
	call, cand := chatStreamCall()
	es, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()

	recvErr := make(chan error, 1)
	go func() {
		_, err := es.Recv(context.Background())
		recvErr <- err
	}()
	if err := es.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-recvErr:
		// Any prompt return (error or terminal event) proves Close unblocked
		// the blocked body read; a hang fails below.
	case <-time.After(2 * time.Second):
		t.Fatal("Recv did not unblock after stream Close")
	}
}
