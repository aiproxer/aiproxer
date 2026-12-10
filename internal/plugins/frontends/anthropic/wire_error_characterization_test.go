package anthropic_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
)

type charErrExecutor struct{ err error }

func (e *charErrExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return nil, e.err
}
func (e *charErrExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }
func (e *charErrExecutor) WallClock() func() time.Time                                { return nil }

func TestWireErrorCharacterization_executeErrors(t *testing.T) {
	t.Parallel()
	body := policyBody(t)
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		{
			name:       "policy_denied_permission_error",
			err:        aipapi.NewPolicyDeniedError("pre_request", "p", "policy_denied", "policy_denied", execerr.PolicyDeniedWireMessage, nil),
			wantStatus: http.StatusForbidden,
			wantType:   "permission_error",
			wantMsg:    execerr.PolicyDeniedWireMessage,
		},
		{
			name:       "policy_failure_overloaded",
			err:        aipapi.NewPolicyFailureError("tool_policy", "p", "policy_timeout", "policy_failure", "", nil),
			wantStatus: http.StatusServiceUnavailable,
			wantType:   "api_error",
			wantMsg:    execerr.PolicyFailureWireMessage,
		},
		{
			name:       "policy_malformed",
			err:        aipapi.NewPolicyMalformedError("completion", "p", "policy_malformed", "policy_malformed", "", nil),
			wantStatus: http.StatusInternalServerError,
			wantType:   "api_error",
			wantMsg:    execerr.PolicyMalformedWireMessage,
		},
		{
			name:       "capability_reject",
			err:        &aipapi.RejectError{Reason: "missing capability"},
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantMsg:    "missing capability",
		},
		{
			name:       "backend_permission_denied",
			err:        &prerequest.RejectError{Message: "backend permission denied"},
			wantStatus: http.StatusForbidden,
			wantType:   "invalid_request_error",
			wantMsg:    "backend permission denied",
		},
		{
			name:       "internal_error",
			err:        errors.New("boom"),
			wantStatus: http.StatusInternalServerError,
			wantType:   "api_error",
			wantMsg:    execerr.InternalWireMessage,
		},
		{
			name:       "billing_denied_insufficient_credit",
			err:        fmt.Errorf("%w: %w", runtime.ErrBillingAdmissionDenied, billingport.ErrInsufficientSpendable),
			wantStatus: http.StatusTooManyRequests,
			wantType:   "invalid_request_error",
			wantMsg:    execerr.InsufficientCreditWireMessage,
		},
		{
			name:       "billing_unavailable",
			err:        fmt.Errorf("%w: %w", runtime.ErrBillingAdmissionDenied, billingport.ErrBillingStoreUnavailable),
			wantStatus: http.StatusServiceUnavailable,
			wantType:   "api_error",
			wantMsg:    execerr.BillingUnavailableWireMessage,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &anthropic.Handler{
				Exec:                 &charErrExecutor{err: tc.err},
				DefaultRouteSelector: "stub:claude-3-5-haiku-20241022",
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status: got %d want %d body=%s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			msg, typ := decodeAnthropicAPIError(t, rr.Body.Bytes())
			if msg != tc.wantMsg || typ != tc.wantType {
				t.Fatalf("got msg=%q type=%q want msg=%q type=%q", msg, typ, tc.wantMsg, tc.wantType)
			}
			_, msg2, typ2 := frontendpipe.MapAnthropicExecuteError(execerr.ClassifyExecute(tc.err))
			if msg2 != tc.wantMsg || typ2 != tc.wantType {
				t.Fatalf("mapper drift: msg=%q type=%q", msg2, typ2)
			}
		})
	}
}

func TestWireErrorCharacterization_malformedRequestJSON(t *testing.T) {
	t.Parallel()
	h := &anthropic.Handler{
		Exec:                 &charErrExecutor{},
		DefaultRouteSelector: "stub:claude-3-5-haiku-20241022",
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte("{")))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status: %d body=%s", rr.Code, rr.Body.String())
	}
	msg, typ := decodeAnthropicAPIError(t, rr.Body.Bytes())
	if msg != "invalid request JSON" || typ != "invalid_request_error" {
		t.Fatalf("got msg=%q type=%q", msg, typ)
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Type != "error" {
		t.Fatalf("envelope type: %q", envelope.Type)
	}
}

func TestWireErrorCharacterization_mediaSourceErrors(t *testing.T) {
	t.Parallel()
	// Claude Messages defines the source unions and Claude API errors defines the envelope.
	// https://platform.claude.com/docs/en/api/messages
	// https://platform.claude.com/docs/en/api/errors
	// AIProxer does not accept the file ID and text/content sources here, so
	// the vendor error for them is not reproduced. https://github.com/aiproxer/aiproxer/issues/869
	for name, tc := range map[string]struct {
		block string
		want  string
	}{
		"file": {
			block: `{"type":"image","source":{"type":"file","file_id":"private-value"}}`,
			want:  `image source.type "file" is not supported`,
		},
		"text": {
			block: `{"type":"document","source":{"type":"text","data":"private-value"}}`,
			want:  `document source.type "text" is not supported`,
		},
		"unsupported value": {
			block: `{"type":"image","source":{"type":"private-value"}}`,
			want:  "image source.type must be base64 or url",
		},
		"non-HTTP URL": {
			block: `{"type":"document","source":{"type":"url","url":"file:///private-value"}}`,
			want:  "document source.url must be an absolute HTTP or HTTPS URL",
		},
		"structural type": {
			block: `{"type":"image","source":{"type":"url","url":{"private-value":1}}}`,
			want:  "invalid request JSON",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := &anthropic.Handler{
				Exec:                 &charErrExecutor{err: errors.New("unexpected execution")},
				DefaultRouteSelector: "stub:fixture",
			}
			body := []byte(`{"model":"fixture","max_tokens":64,"messages":[{"role":"user","content":[` + tc.block + `]}]}`)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status: %d body=%s", rr.Code, rr.Body.String())
			}
			msg, typ := decodeAnthropicAPIError(t, rr.Body.Bytes())
			if msg != tc.want || typ != "invalid_request_error" {
				t.Fatalf("got msg=%q type=%q, want msg=%q type=invalid_request_error", msg, typ, tc.want)
			}
		})
	}
}
