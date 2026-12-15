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
	body := paddedJSONBody(`{"id":"1","message":{"role":"assistant","content":[{"type":"text","text":"`, `"}]},"finish_reason":"COMPLETE"}`, (8<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{APIOrigin: srv.URL}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.Open(context.Background(), nonStreamingChatCall(), "command-r")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize chat response: err=%v, want exceeds error", err)
	}
}

func TestListModels_OversizeResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"models":[{"name":"command-r","endpoints":["chat"],"pad":"`, `"}]}`, (4<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{APIOrigin: srv.URL}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.ListModels(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize list models response: err=%v, want exceeds error", err)
	}
}

func TestListModels_OversizeErrorResponse_KeepsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(strings.Repeat("a", (4<<20)+1)))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{APIOrigin: srv.URL}
	cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: srv.Client()}
	_, err := cl.ListModels(context.Background(), 0)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("oversize 503 list models response: err=%v, want HTTPError status 503", err)
	}
}

var errFailingBody = errors.New("probe body read failure")

type failingBodyReader struct{}

func (failingBodyReader) Read([]byte) (int, error) { return 0, errFailingBody }

type countingBodyReader struct {
	left     int64
	consumed int64
}

func (r *countingBodyReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.left {
		n = r.left
	}
	r.left -= n
	r.consumed += n
	return int(n), nil
}

type staticBodyTransport struct {
	status int
	body   io.ReadCloser
}

func (t staticBodyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: t.status, Header: make(http.Header), Body: t.body}, nil
}

func TestListModels_UnreadableErrorBody_KeepsHTTPError(t *testing.T) {
	cl := &Client{
		Config:        Config{APIOrigin: "https://example.invalid"},
		TokenProvider: StaticTokenProvider("t"),
		HTTPClient: &http.Client{Transport: staticBodyTransport{
			status: http.StatusServiceUnavailable,
			body:   io.NopCloser(failingBodyReader{}),
		}},
	}
	_, err := cl.ListModels(context.Background(), 0)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unreadable 503 list models response: err=%v, want HTTPError status 503", err)
	}
}

func TestListModels_OversizeErrorBody_StopsAfterDiscardBound(t *testing.T) {
	body := &countingBodyReader{left: 5 << 20}
	cl := &Client{
		Config:        Config{APIOrigin: "https://example.invalid"},
		TokenProvider: StaticTokenProvider("t"),
		HTTPClient: &http.Client{Transport: staticBodyTransport{
			status: http.StatusServiceUnavailable,
			body:   io.NopCloser(body),
		}},
	}
	_, err := cl.ListModels(context.Background(), 0)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("oversize 503 list models response: err=%v, want HTTPError status 503", err)
	}
	if body.consumed > 4096 {
		t.Fatalf("oversize 503 list models response consumed %d body bytes, want <= 4096 discard bound", body.consumed)
	}
}
