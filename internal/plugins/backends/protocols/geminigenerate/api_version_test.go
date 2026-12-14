package geminigenerate

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"google.golang.org/genai"
)

// The in-process gemini backend is the Gemini Developer API (API-key) backend;
// Vertex is a separate connector. A process-wide SDK env switch or a new SDK
// default must not change the upstream path this backend calls.
func TestNewBackend_streamUsesGeminiDeveloperAPIV1beta(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "v1")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "1")

	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(credentialRotationSuccessSSE))
	}))
	t.Cleanup(srv.Close)

	be := NewBackend(Config{
		BackendID:  "gemini-version-test",
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		HTTPClient: srv.Client(),
	})
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	stream, openErr := be.Open(t.Context(), call, cand)
	if stream != nil {
		if _, err := aipapi.Collect(t.Context(), stream); err != nil && openErr == nil {
			openErr = err
		}
	}

	mu.Lock()
	paths := append([]string(nil), got...)
	mu.Unlock()
	const want = "/v1beta/models/gemini-2.0-flash:streamGenerateContent?alt=sse"
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("upstream request URIs = %q, want exactly [%q]", paths, want)
	}
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
}

func TestNewGenaiClient_unaryUsesGeminiDeveloperAPIV1beta(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "v1")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "1")

	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	t.Cleanup(srv.Close)

	cli, err := newGenaiClient(t.Context(), Config{BaseURL: srv.URL, HTTPClient: srv.Client()}, "test-key")
	if err != nil {
		t.Fatalf("newGenaiClient: %v", err)
	}
	_, err = cli.Models.GenerateContent(t.Context(), "gemini-2.0-flash",
		[]*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)}, nil)

	mu.Lock()
	paths := append([]string(nil), got...)
	mu.Unlock()
	const want = "/v1beta/models/gemini-2.0-flash:generateContent"
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("upstream request URIs = %q, want exactly [%q]", paths, want)
	}
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}
}
