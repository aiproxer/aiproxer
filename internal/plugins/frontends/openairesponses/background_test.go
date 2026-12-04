package openairesponses_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestHandlerRejectsBackgroundBeforeProvider(t *testing.T) {
	for _, tc := range []struct {
		name, control string
		compressed    bool
		large         bool
		wantStatus    int
		wantError     string
	}{
		{name: "true", control: `,"background":true`, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "true with differently cased key", control: `,"background":true,"Background":false`, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "duplicate exact key", control: `,"background":true,"background":false`, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "duplicate escaped key", control: `,"backgrou\u006ed":true,"background":null`, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "gzip true", control: `,"background":true`, compressed: true, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "large true", control: `,"background":true`, large: true, wantStatus: http.StatusBadRequest, wantError: "background"},
		{name: "false", control: `,"background":false`, wantStatus: http.StatusOK},
		{name: "null", control: `,"background":null`, wantStatus: http.StatusOK},
		{name: "invalid type", control: `,"background":"true"`, wantStatus: http.StatusBadRequest, wantError: "invalid request JSON"},
		{name: "absent", wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capture sync.Map
			executor := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOpaqueExtensions), "ok", &capture)
			handler := &openairesponses.Handler{Exec: executor, DefaultRouteSelector: "stub:gpt-4o"}
			input := "hello"
			if tc.large {
				input = strings.Repeat("x", (1<<20)+20)
				handler.LargePayload = frontendpipe.LargePayloadConfig{Enabled: true, ThresholdBytes: 1024, SpoolDir: t.TempDir()}
			}
			body := []byte(`{"model":"gpt-4o","input":"` + input + `"` + tc.control + `}`)
			if tc.compressed {
				var compressed bytes.Buffer
				writer := gzip.NewWriter(&compressed)
				if _, err := writer.Write(body); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				body = compressed.Bytes()
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if tc.compressed {
				req.Header.Set("Content-Encoding", "gzip")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			raw, called := capture.Load("last")
			if rec.Code != tc.wantStatus || called != (tc.wantStatus == http.StatusOK) {
				t.Fatalf("status=%d backend_called=%t, want status=%d: %s", rec.Code, called, tc.wantStatus, rec.Body)
			}
			if called {
				call := testkit.MustAIPCall(t, raw)
				if _, found := call.Extensions[openrouterwire.ExtraBodyExtPrefix+"background"]; found {
					t.Fatal("ordinary inference forwarded the background control")
				}
				return
			}
			var envelope struct {
				Error struct {
					Type, Message string
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Error.Type != "invalid_request_error" || !strings.Contains(envelope.Error.Message, tc.wantError) {
				t.Fatalf("unexpected OpenAI error: %s", rec.Body)
			}
		})
	}
}

func TestProfileDeclinesBackgroundControl(t *testing.T) {
	profile := openairesponses.NewProfile()
	for _, value := range []string{"true", "false"} {
		t.Run(value, func(t *testing.T) {
			body := []byte(`{"model":"gpt-4o","input":"hello","background":` + value + `}`)
			_, err := profile.CompileProof(t.Context(), defaultProofInput(body, "stub:gpt-4o", nil))
			if err == nil {
				t.Fatal("raw wire accepted the background control")
			}
		})
	}
}
