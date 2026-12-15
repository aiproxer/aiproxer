package bedrock_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream/eventstreamapi"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func bedrockTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

type dripFrame struct {
	eventType string
	payload   map[string]any
}

// dripBedrockServer speaks Bedrock ConverseStream event-stream framing,
// flushing one frame per gap so the body stays open far longer than a
// short http.Client.Timeout.
func dripBedrockServer(t *testing.T, frames []dripFrame, gap time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		enc := eventstream.NewEncoder()
		for i, frame := range frames {
			if i > 0 {
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			payload, err := json.Marshal(frame.payload)
			if err != nil {
				return
			}
			msg := eventstream.Message{
				Headers: []eventstream.Header{
					{Name: eventstreamapi.MessageTypeHeader, Value: eventstream.StringValue(eventstreamapi.EventMessageType)},
					{Name: eventstreamapi.EventTypeHeader, Value: eventstream.StringValue(frame.eventType)},
					{Name: eventstreamapi.ContentTypeHeader, Value: eventstream.StringValue("application/json")},
				},
				Payload: payload,
			}
			if err := enc.Encode(w, msg); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A ConverseStream whose events keep arriving must outlive
// http.Client.Timeout: Client.Timeout covers the full body read, so the
// streaming execution path must not inherit it (#3054).
func TestStreamingConverse_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	frames := []dripFrame{
		{"messageStart", map[string]any{"role": "assistant"}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "a"}}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "b"}}},
		{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
		{"messageStop", map[string]any{"stopReason": "end_turn"}},
	}
	srv := dripBedrockServer(t, frames, 150*time.Millisecond)
	timedClient := bedrockTimeoutClient(80 * time.Millisecond)
	be := newTestBedrock(t, backend.Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
		BaseEndpoint:    srv.URL,
		DisableHTTPS:    true,
		HTTPClient:      timedClient,
	})
	call := aipapi.Call{
		ID:    "drip3054",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: backend.ID, Model: "anthropic.claude-3-haiku-20240307-v1:0"},
	}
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
	if timedClient.Timeout != 80*time.Millisecond {
		t.Fatalf("shared client mutated: Timeout=%v, want 80ms", timedClient.Timeout)
	}
}
