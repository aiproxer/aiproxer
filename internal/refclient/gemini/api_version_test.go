package gemini_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/refclient/gemini"
	"google.golang.org/genai"
)

// The refclient emulates the Gemini Developer API, so both RPCs must stay on
// v1beta regardless of a new SDK default or a process-wide env override.
func TestNew_unaryAndStreamUseGeminiDeveloperAPIV1beta(t *testing.T) {
	t.Setenv("GOOGLE_GENAI_API_VERSION", "v1")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "1")

	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.RequestURI())
		mu.Unlock()
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]}}]}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	t.Cleanup(srv.Close)

	cli, err := gemini.New(t.Context(), gemini.Config{
		APIKey:     "test-key",
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, unaryErr := cli.GenerateContent(t.Context(), "gemini-2.0-flash",
		[]*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)}, nil)
	var streamErr error
	for _, chunkErr := range cli.GenerateContentStream(t.Context(), "gemini-2.0-flash",
		[]*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)}, nil) {
		if chunkErr != nil {
			streamErr = chunkErr
			break
		}
	}
	if unaryErr == nil {
		unaryErr = streamErr
	}

	mu.Lock()
	paths := append([]string(nil), got...)
	mu.Unlock()
	want := []string{
		"/v1beta/models/gemini-2.0-flash:generateContent",
		"/v1beta/models/gemini-2.0-flash:streamGenerateContent?alt=sse",
	}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("upstream request URIs = %q, want exactly %q", paths, want)
	}
	if unaryErr != nil {
		t.Fatalf("GenerateContent/GenerateContentStream: %v", unaryErr)
	}
}
