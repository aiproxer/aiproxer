package openairesponses_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func responsesTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

func responsesDelta(seq int, delta string) string {
	return "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":" +
		string(rune('0'+seq)) + ",\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"" + delta + "\"}\n\n"
}

const responsesCompleted = "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":{\"id\":\"resp_drip\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ab\"}]}]}}\n\n"

func dripResponsesServer(t *testing.T, gap time.Duration) *httptest.Server {
	t.Helper()
	chunks := []string{responsesDelta(1, "a"), responsesDelta(2, "b"), responsesCompleted, "data: [DONE]\n\n"}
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

func responsesStreamCall() (aipapi.Call, routing.AttemptCandidate) {
	call := aipapi.Call{
		ID:    "drip",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "gpt-4o-mini"}, Key: "openai-responses:gpt-4o-mini"}
	return call, cand
}

// A Responses stream whose events keep arriving must outlive
// http.Client.Timeout (#3042).
func TestStreamingResponses_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripResponsesServer(t, 150*time.Millisecond)
	be := backend.New(backend.Config{
		BaseURL:       srv.URL + "/v1",
		APIKey:        "sk-test",
		HTTPClient:    responsesTimeoutClient(80 * time.Millisecond),
		SDKMaxRetries: new(int),
	})
	call, cand := responsesStreamCall()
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

func TestNonStreamingResponses_stillHonorsClientTimeout(t *testing.T) {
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
		_, _ = io.WriteString(w, `{"id":"resp_slow","object":"response","created_at":1715620000,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"m1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"slow"}]}]}`)
	}))
	t.Cleanup(srv.Close)
	be := backend.New(backend.Config{
		BaseURL:       srv.URL + "/v1",
		APIKey:        "sk-test",
		HTTPClient:    responsesTimeoutClient(80 * time.Millisecond),
		SDKMaxRetries: new(int),
	})
	call, cand := responsesStreamCall()
	call.Invocation.TransportMode = aipapi.TransportModeNonStreaming
	es, err := be.Open(context.Background(), call, cand)
	if err == nil {
		_ = es.Close()
		t.Fatal("non-streaming call unexpectedly succeeded past ClientTimeout; whole-body timeout protection must remain")
	}
}
