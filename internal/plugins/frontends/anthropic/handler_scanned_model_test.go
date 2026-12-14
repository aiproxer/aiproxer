package anthropic_test

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHandlerScannedModelParity drives the buffered pipe path end to end
// (preflight scan -> scanned model evidence -> decode) and pins the wire
// outcome for non-string, duplicate, folded, escaped, and null model
// members against the historical whole-body model read. The wire writer
// collapses every decode failure to one client message, so this level
// distinguishes decode-rejected from executor-reached; the finer
// invalid-json vs model-required error texts are pinned by
// TestDecodeMessageRequestScannedModelEquivalence.
func TestHandlerScannedModelParity(t *testing.T) {
	t.Parallel()
	suffix := `,"max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`
	model := `"claude-3-5-haiku-20241022"`
	cases := []struct {
		name    string
		body    string
		wantErr string // substring of the decode error message; empty means decode succeeds and the executor is reached.
	}{
		{name: "numeric", body: `{"model":123` + suffix, wantErr: "invalid request JSON"},
		{name: "duplicate string to numeric", body: `{"model":` + model + `,"model":123` + suffix, wantErr: "invalid request JSON"},
		{name: "duplicate numeric to string", body: `{"model":123,"model":` + model + suffix},
		{name: "folded only", body: `{"Model":` + model + suffix, wantErr: "invalid request JSON"},
		{name: "escaped key", body: `{"mod\u0065l":` + model + suffix},
		{name: "null", body: `{"model":null` + suffix, wantErr: "invalid request JSON"},
		{name: "object value", body: `{"model":{"x":1}` + suffix, wantErr: "invalid request JSON"},
		{name: "absent", body: `{` + suffix[1:], wantErr: "invalid request JSON"},
	}
	h := newPolicyHandler(errors.New("executor sentinel"))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(tc.body)))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if tc.wantErr != "" {
				if rr.Code != http.StatusBadRequest {
					t.Fatalf("status: got %d want %d body=%s", rr.Code, http.StatusBadRequest, rr.Body.String())
				}
				msg, _ := decodeAnthropicAPIError(t, rr.Body.Bytes())
				if !strings.Contains(msg, tc.wantErr) {
					t.Fatalf("message: got %q want substring %q", msg, tc.wantErr)
				}
				return
			}
			if strings.Contains(rr.Body.String(), "invalid request JSON") || strings.Contains(rr.Body.String(), "model is required") {
				t.Fatalf("decode must succeed and reach the executor, body=%s", rr.Body.String())
			}
		})
	}
}
