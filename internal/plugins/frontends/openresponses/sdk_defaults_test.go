package openresponses_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSDKCreateDefaults(t *testing.T) {
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", nil)
	handler := openresponses.NewHandler(openresponses.HandlerConfig{Executor: ex, AllowUnauthenticated: true})
	for _, tc := range []struct {
		controls string
		status   int
	}{
		{`"truncation":"disabled","include":[]`, http.StatusOK},
		{`"truncation":"auto"`, http.StatusBadRequest},
		{`"include":["reasoning.encrypted_content"]`, http.StatusBadRequest},
	} {
		t.Run(tc.controls, func(t *testing.T) {
			body := `{"model":"stub:gpt-4o","input":"hi","store":false,` + tc.controls + `}`
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("HTTP %d, want %d: %s", w.Code, tc.status, w.Body)
			}
		})
	}
}
