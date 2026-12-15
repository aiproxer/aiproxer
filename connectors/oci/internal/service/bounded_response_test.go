package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func paddedJSONBody(prefix, suffix string, total int) string {
	pad := total - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	return prefix + strings.Repeat("a", pad) + suffix
}

func nonStreamingChatCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenAIChatCompletions,
			DeliveryMode:  aipapi.DeliveryModeNonStreaming,
			TransportMode: aipapi.TransportModeNonStreaming,
		},
	}
}

func TestOpen_OversizeNonStreamingResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"choices":[{"message":{"role":"ASSISTANT","content":[{"type":"TEXT","text":"`, `"}]}}]}`, (8<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Region: "r", CompartmentID: "c", APIOrigin: srv.URL}
	cl := &Client{Config: cfg, Signer: streamingTimeoutSigner{}, HTTPClient: srv.Client()}
	_, err := cl.Open(context.Background(), nonStreamingChatCall(), "model-x")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize chat response: err=%v, want exceeds error", err)
	}
}

func TestListModels_OversizeResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"items":[{"id":"m1","displayName":"Model","pad":"`, `"}]}`, (4<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Region: "r", CompartmentID: "c", APIOrigin: srv.URL}
	cl := &Client{Config: cfg, Signer: streamingTimeoutSigner{}, HTTPClient: srv.Client()}
	_, err := cl.ListModels(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize list models response: err=%v, want exceeds error", err)
	}
}
