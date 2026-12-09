//go:build integration

package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaicodex"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_GeminiSDK(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	t.Setenv("GEMINI_API_KEY", "gemini-test-key")
	bodies := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.0-flash","displayName":"Flash"}]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			select {
			case bodies <- data:
			default:
				http.Error(w, "unexpected attempt", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"sdk-ok\"}],\"role\":\"model\"},\"finishReason\":\"STOP\"}],\"modelVersion\":\"gemini-2.0-flash\",\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	var stored int64
	handler := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: gemini
      enabled: true
      config: {}
  backends:
    - kind: gemini
      id: target
      enabled: true
      config:
        base_url: %q
`, upstream.URL), func(_ context.Context, call *aipapi.Call) {
		stored = canonicalSpilledTextLen(*call)
	})
	prompt := strings.Repeat("sample", 16<<10) + " <é>"
	body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%q}]}]}`, prompt)
	rec := postCanonicalSpill(t, handler, "/v1beta/models/gemini-2.0-flash:generateContent", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "sdk-ok")
	require.Equal(t, int64(len(prompt)), stored)
	var got struct {
		Contents []struct {
			Role  string
			Parts []struct{ Text string }
		}
	}
	select {
	case wire := <-bodies:
		require.NoError(t, json.Unmarshal(wire, &got))
	default:
		t.Fatal("no Gemini SDK upload")
	}
	require.Len(t, got.Contents, 1)
	require.Equal(t, "user", got.Contents[0].Role)
	require.Len(t, got.Contents[0].Parts, 1)
	require.True(t, got.Contents[0].Parts[0].Text == prompt, "SDK prompt bytes changed")
	assertNoCanonicalSpillFiles(t, dir)
}

func TestCanonicalSpillHost_ExecutableCodexConnector(t *testing.T) {
	pluginRoot := runtimebundle.StageCodexForTest(t)
	manifestPath := filepath.Join(pluginRoot, "plugin.backendplugin.json")
	manifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	declared := strings.Replace(string(manifest), `"kind":"openai-codex",`, `"kind":"openai-codex","execution_class":"inference",`, 1)
	require.NotEqual(t, string(manifest), declared)
	require.NoError(t, os.WriteFile(manifestPath, []byte(declared), 0o600))
	dir := canonicalSpillTestDir(t)
	t.Setenv("OPENAI_CODEX_ACCESS_TOKEN", "codex-key")
	emulator := refbackend.New(refbackend.Config{Token: "codex-key", OutputText: "connector-ok"})
	upstream := httptest.NewServer(emulator.Handler())
	t.Cleanup(upstream.Close)
	var stored int64
	handler := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
access:
  mode: single_user
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  backend_discovery:
    enabled: true
    development_mode: true
    paths: [%q]
    instances:
      target:
        kind: openai-codex
  frontends:
    - id: openai-responses
      enabled: true
      config: {}
  backends:
    - kind: openai-codex
      id: target
      enabled: true
      config:
        base_url: %q
        catalog_enabled: false
`, pluginRoot, upstream.URL), func(_ context.Context, call *aipapi.Call) {
		stored = canonicalSpilledTextLen(*call)
	})
	prompt := strings.Repeat("report ", 11<<10) + " <é>"
	body := fmt.Sprintf(`{"model":"target:openai-codex/gpt-5.3-codex-spark","input":%q,"stream":true}`, prompt)
	rec := postCanonicalSpill(t, handler, "/v1/responses", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "connector-ok")
	require.Contains(t, rec.Body.String(), "response.completed")
	require.Equal(t, int64(len(prompt)), stored)
	got := emulator.LatestRequest()
	require.Equal(t, "Bearer codex-key", got.Authorization)
	input, err := json.Marshal(got.Body["input"])
	require.NoError(t, err)
	encoded, err := json.Marshal(prompt)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(input), string(encoded)), "executable connector did not receive the full prompt")
	assertNoCanonicalSpillFiles(t, dir)
}

func canonicalSpilledTextLen(call aipapi.Call) int64 {
	var total int64
	for _, item := range aipapi.NormalizedItems(call) {
		for _, part := range item.Content {
			if part.Kind == aipapi.ContentPartText && part.TextBlob != nil {
				total += part.TextLen()
			}
		}
	}
	return total
}
