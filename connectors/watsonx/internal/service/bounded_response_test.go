package service

import (
	"context"
	"errors"
	"io"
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

func nonStreamingCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenAIChatCompletions,
			DeliveryMode:  aipapi.DeliveryModeNonStreaming,
			TransportMode: aipapi.TransportModeNonStreaming,
		},
	}
}

func oversizeServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenChat_OversizeNonStreamingResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"choices":[{"message":{"role":"assistant","content":"`, `"}}]}`, (8<<20)+1)
	srv := oversizeServer(t, body)
	cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: "chat", APIVersion: "2024-01-01"}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.Open(context.Background(), nonStreamingCall(), "model-x")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize chat response: err=%v, want exceeds error", err)
	}
}

func TestOpenChat_ResponseAtCap_Succeeds(t *testing.T) {
	body := paddedJSONBody(`{"choices":[{"message":{"role":"assistant","content":"`, `"}}]}`, 8<<20)
	srv := oversizeServer(t, body)
	cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: "chat", APIVersion: "2024-01-01"}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	es, err := cl.Open(context.Background(), nonStreamingCall(), "model-x")
	if err != nil {
		t.Fatalf("at-cap chat response: err=%v, want success", err)
	}
	_ = es.Close()
}

func TestOpenGeneration_OversizeNonStreamingResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"results":[{"generated_text":"`, `","stop_reason":"MAX_TOKENS"}]}`, (8<<20)+1)
	srv := oversizeServer(t, body)
	cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: "generation", APIVersion: "2024-01-01"}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.Open(context.Background(), nonStreamingCall(), "model-x")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize generation response: err=%v, want exceeds error", err)
	}
}

func TestListModels_OversizeFoundationResponse_ReturnsExceedsError(t *testing.T) {
	padded := paddedJSONBody(`{"resources":[{"model_id":"ibm/model","label":"`, `","functions":[{"id":"text_chat"}]}]}`, (4<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "foundation_model_specs") {
			_, _ = w.Write([]byte(padded))
			return
		}
		_, _ = w.Write([]byte(`{"resources":[]}`))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: "chat", APIVersion: "2024-01-01"}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.ListModels(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize foundation models response: err=%v, want exceeds error", err)
	}
}

func TestListModels_OversizeDeploymentsResponse_ReturnsExceedsError(t *testing.T) {
	padded := paddedJSONBody(`{"resources":[{"metadata":{"id":"dep1","name":"`, `"},"entity":{"name":"D","status":{"state":"ready"}}}]}`, (4<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "foundation_model_specs") {
			_, _ = w.Write([]byte(`{"resources":[]}`))
			return
		}
		_, _ = w.Write([]byte(padded))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: "chat", APIVersion: "2024-01-01"}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.ListModels(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize deployments response: err=%v, want exceeds error", err)
	}
}

func TestIAMTokenProvider_OversizeTokenResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"access_token":"tok","token_type":"`, `","expires_in":3600}`, (1<<20)+1)
	srv := oversizeServer(t, body)
	p := NewIAMTokenProvider(srv.URL, "key", srv.Client())
	_, err := p.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize iam token response: err=%v, want exceeds error", err)
	}
}

func TestIAMTokenProvider_OversizeErrorResponse_KeepsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(strings.Repeat("a", (1<<20)+1)))
	}))
	t.Cleanup(srv.Close)
	p := NewIAMTokenProvider(srv.URL, "key", srv.Client())
	_, err := p.Token(context.Background())
	var iamErr *IAMError
	if !errors.As(err, &iamErr) || iamErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("oversize 401 iam response: err=%v, want IAMError status 401", err)
	}
}

var errFailingBody = errors.New("probe body read failure")

type failingBodyReader struct{}

func (failingBodyReader) Read([]byte) (int, error) { return 0, errFailingBody }

type staticBodyTransport struct {
	status int
	body   io.ReadCloser
}

func (t staticBodyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: t.status, Header: make(http.Header), Body: t.body}, nil
}

func TestIAMTokenProvider_UnreadableErrorBody_KeepsStatusError(t *testing.T) {
	hc := &http.Client{Transport: staticBodyTransport{
		status: http.StatusUnauthorized,
		body:   io.NopCloser(failingBodyReader{}),
	}}
	p := NewIAMTokenProvider("https://iam.example.invalid", "key", hc)
	_, err := p.Token(context.Background())
	var iamErr *IAMError
	if !errors.As(err, &iamErr) || iamErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unreadable 401 iam response: err=%v, want IAMError status 401", err)
	}
}
