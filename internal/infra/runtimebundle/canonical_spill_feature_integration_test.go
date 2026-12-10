//go:build integration

package runtimebundle_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_SecretPolicyAndLegacyPartHook(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	const secret = "spill-fixture-secret-no-real-credential"
	t.Setenv("AIP_SPILL_HOST_TEST_SECRET", secret)
	upstreamBodies := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture"}]}`)
		case "/v1/chat/completions":
			data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				http.Error(w, "read failed", http.StatusInternalServerError)
				return
			}
			select {
			case upstreamBodies <- data:
			default:
				http.Error(w, "unexpected attempt", http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, `{"id":"chatcmpl-fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-ok"},"finish_reason":"stop"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	const cfg = `server:
  address: "127.0.0.1:0"
access:
  mode: single_user
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: target
      enabled: true
      config:
        backend_prefix: target
        base_url: %q
  features:
    - id: secrets-guard
      enabled: true
      config:
        action: %s
        single_user:
          include_popular_env: false
          include_env: [AIP_SPILL_HOST_TEST_SECRET]
        redaction:
          preserve_prefix: false
    - id: ref-request-suffix
      enabled: true
      config:
        suffix: " [legacy-hook]"
`
	const request = `{"model":"target:fixture","messages":[{"role":"user","content":%q}]}`
	for _, action := range []string{"block", "redact"} {
		t.Run(action, func(t *testing.T) {
			var spilled int64
			var filesAtIngress int
			handler := canonicalSpillTestHandler(t, fmt.Sprintf(cfg, upstream.URL+"/v1", action), func(_ context.Context, call *aipapi.Call) {
				spilled = 0
				for _, m := range call.Messages {
					for _, p := range m.Parts {
						if p.TextBlob != nil {
							spilled += p.TextLen()
						}
					}
				}
				paths, err := filepath.Glob(filepath.Join(dir, "aip_spill_*.tmp"))
				require.NoError(t, err)
				filesAtIngress = len(paths)
			})
			for _, prefix := range []string{"small ", strings.Repeat("sample", 16<<10) + " "} {
				prompt := prefix + secret + " tail"
				rec := postCanonicalSpill(t, handler, "/v1/chat/completions", fmt.Sprintf(request, prompt))
				if len(prefix) > 65536 {
					require.Equal(t, int64(len(prompt)), spilled)
					require.Equal(t, 1, filesAtIngress)
				} else {
					require.Zero(t, spilled)
					require.Zero(t, filesAtIngress)
				}
				require.NotContains(t, rec.Body.String(), secret)
				if action == "block" {
					require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
					require.Empty(t, upstreamBodies, "blocked content reached an upstream")
				} else {
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), "fixture-ok")
					select {
					case body := <-upstreamBodies:
						require.False(t, strings.Contains(string(body), secret), "synthetic secret reached upstream")
						assertSpillHostPrompt(t, body, prefix+strings.Repeat("*", len(secret))+" tail [legacy-hook]")
					default:
						t.Fatal("redacted request did not reach upstream")
					}
				}
				assertNoCanonicalSpillFiles(t, dir)
			}
		})
	}
}
