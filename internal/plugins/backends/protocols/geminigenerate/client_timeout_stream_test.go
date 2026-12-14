package geminigenerate

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func geminiTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

func geminiTextChunk(text string) string {
	return `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"` + text + `"}]}}]}` + "\n\n"
}

func dripGeminiServer(t *testing.T, gap time.Duration) *httptest.Server {
	t.Helper()
	chunks := []string{
		geminiTextChunk("a"),
		geminiTextChunk("b"),
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}]}` + "\n\n",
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

// generateContentStream is streaming-only, so the genai client built for it
// must not inherit the shared client's whole-body Client.Timeout (#3042,
// same mechanism as the OpenAI seams).
func TestStreaming_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripGeminiServer(t, 150*time.Millisecond)
	be := NewBackend(Config{
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		HTTPClient: geminiTimeoutClient(80 * time.Millisecond),
	})
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
	stream, err := be.Open(t.Context(), call, cand)
	if err != nil {
		t.Fatal(err)
	}
	collected, err := aipapi.Collect(t.Context(), stream)
	if err != nil {
		t.Fatalf("collecting drip stream killed by client timeout: %v", err)
	}
	if got := collected.Text.String(); got != "ab" {
		t.Fatalf("stream text: got %q, want %q", got, "ab")
	}
}
