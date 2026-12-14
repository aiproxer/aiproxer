package anthropicmessages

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

func anthropicTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

func anthropicTextDeltaEvent(text string) string {
	return "event: content_block_delta\ndata: " +
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}` + "\n\n"
}

func dripAnthropicServer(t *testing.T, gap time.Duration) *httptest.Server {
	t.Helper()
	chunks := []string{
		"event: message_start\ndata: " +
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-3-5-haiku-20241022","content":[],"stop_reason":"","stop_sequence":"","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n\n",
		"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n",
		anthropicTextDeltaEvent("a"),
		anthropicTextDeltaEvent("b"),
		"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n",
		"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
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

// newSDKClientForSecret builds the SDK client for both Open paths (noAuth
// and credentialed), and both end in Messages.NewStreaming, so the
// SDK client built there must not inherit the shared client's whole-body
// Client.Timeout (#3042, same mechanism as the OpenAI seams).
func TestStreaming_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	srv := dripAnthropicServer(t, 150*time.Millisecond)
	be := NewBackend(Config{
		BackendID:     "anthropic-timeout-test",
		BaseURL:       srv.URL,
		APIKey:        "sk-ant-test",
		HTTPClient:    anthropicTimeoutClient(80 * time.Millisecond),
		SDKMaxRetries: new(int),
	})
	call, cand := rotationTestCall()
	stream, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatal(err)
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("collecting drip stream killed by client timeout: %v", err)
	}
	if got := collected.Text.String(); got != "ab" {
		t.Fatalf("stream text: got %q, want %q", got, "ab")
	}
}
