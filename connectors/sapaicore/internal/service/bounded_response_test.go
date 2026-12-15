package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func paddedJSONBody(prefix, suffix string, total int) string {
	pad := total - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	return prefix + strings.Repeat("a", pad) + suffix
}

func TestListModels_OversizeResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"count":1,"resources":[{"id":"dep1","status":"RUNNING","pad":"`, `"}]}`, (4<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{ResourceGroup: "rg", APIOrigin: srv.URL}
	var sk ServiceKey
	sk.ServiceURLs.AIAPIURL = srv.URL
	_, err := ListModels(context.Background(), cfg, sk, StaticTokenProvider("t"), srv.Client(), 0)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize list models response: err=%v, want exceeds error", err)
	}
}

func TestOAuthTokenProvider_OversizeTokenResponse_ReturnsExceedsError(t *testing.T) {
	body := paddedJSONBody(`{"access_token":"tok","token_type":"`, `","expires_in":3600}`, (1<<20)+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	tp := NewOAuthTokenProvider(srv.URL+"/oauth/token", "cid", "secret", srv.Client())
	_, err := tp.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize oauth token response: err=%v, want exceeds error", err)
	}
}

func TestOAuthTokenProvider_OversizeErrorResponse_OmitsTruncatedBody(t *testing.T) {
	body := "upstream-diagnostic:" + strings.Repeat("a", 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	tp := NewOAuthTokenProvider(srv.URL+"/oauth/token", "cid", "secret", srv.Client())
	_, err := tp.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("oversize 401 oauth response: err=%v, want status 401 error", err)
	}
	if strings.Contains(err.Error(), "upstream-diagnostic") || strings.Contains(err.Error(), strings.Repeat("a", 4096)) || len(err.Error()) > 512 {
		t.Fatalf("oversize 401 oauth response echoes truncated body: err len=%d, want status-only diagnostic", len(err.Error()))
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

func TestListModels_UnreadableErrorBody_KeepsStatusError(t *testing.T) {
	hc := &http.Client{Transport: staticBodyTransport{
		status: http.StatusServiceUnavailable,
		body:   io.NopCloser(failingBodyReader{}),
	}}
	cfg := Config{ResourceGroup: "rg", APIOrigin: "https://example.invalid"}
	var sk ServiceKey
	_, err := ListModels(context.Background(), cfg, sk, StaticTokenProvider("t"), hc, 0)
	if err == nil || !strings.Contains(err.Error(), "failed with status 503") || strings.Contains(err.Error(), errFailingBody.Error()) {
		t.Fatalf("unreadable 503 list models response: err=%v, want status 503 error without body read failure", err)
	}
}
