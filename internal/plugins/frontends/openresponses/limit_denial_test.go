package openresponses_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func turnLimit(t *testing.T, class aipapi.LimitDenialClass, reason aipapi.LimitDenialReason) error {
	t.Helper()
	d, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: class, Reason: reason, RetryAfterSeconds: 3, RetryEstimated: true})
	require.NoError(t, err)
	return fmt.Errorf("private-provider-lease: %w", d)
}

// Open Responses error categories: https://www.openresponses.org/specification#errors
func TestLimitDenial_CreateAndCompactHTTP(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"stream", "/openresponses/v1/responses", `{"model":"gpt-4o","input":"hi","store":false,"stream":true}`},
		{"collect", "/openresponses/v1/responses", `{"model":"gpt-4o","input":"hi","store":false,"stream":false}`},
		{"compact", "/openresponses/v1/responses/compact", `{"model":"gpt-4o","input":"hi"}`},
	} {
		for _, refusal := range []struct {
			err                error
			status             int
			typ, code, message string
		}{
			{turnLimit(t, aipapi.LimitClassCaller, aipapi.LimitReasonRate), 429, "too_many_requests", "rate_limit_exceeded", "request rate limit reached"},
			{turnLimit(t, aipapi.LimitClassOverload, aipapi.LimitReasonHostPressure), 503, "server_error", "server_is_overloaded", "host pressure: service unavailable"},
		} {
			for _, collect := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/recv=%t", tc.name, refusal.status, collect), func(t *testing.T) {
					exec := &streamingExecutor{err: refusal.err}
					stream := &streamingEventStream{err: refusal.err}
					if collect {
						exec.stream, exec.err = stream, nil
					}
					w := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
					req.Header.Set("Content-Type", "application/json")
					openresponses.NewHandler(openresponses.HandlerConfig{AllowUnauthenticated: true, Executor: exec}).ServeHTTP(w, req)
					assert.Equal(t, refusal.status, w.Code, w.Body.String())
					assert.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
					assert.Equal(t, "3", w.Result().Header.Get("Retry-After"))
					assert.Empty(t, w.Result().Header.Get("x-should-retry"))
					var body struct {
						Error struct{ Type, Code, Message string }
					}
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
					assert.Equal(t, refusal.typ, body.Error.Type)
					assert.Equal(t, refusal.code, body.Error.Code)
					assert.Contains(t, body.Error.Message, refusal.message)
					assert.Contains(t, body.Error.Message, "estimated")
					assert.NotContains(t, w.Body.String(), "private-provider-lease")
					assert.Equal(t, 1, exec.calls)
					if collect {
						assert.Equal(t, 1, stream.closeCount())
					}
				})
			}
		}
	}
}

type unavailableLeaseProvider struct {
	authority.ConcurrencyProvider
	cause      error
	admissions int
	admitHook  func(context.Context)
}

func (p *unavailableLeaseProvider) AdmitLease(ctx context.Context, _ authority.LeaseAdmission) (authority.LeaseDecision, error) {
	p.admissions++
	if p.admitHook != nil {
		p.admitHook(ctx)
	}
	return authority.LeaseDecision{}, p.cause
}

// Open Responses error categories: https://www.openresponses.org/specification#errors
func TestAuthorityUnavailable_HTTPDiagnosticCauses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"upstream throttle", execbackend.ErrResourceExhausted},
		{"diagnostic stream error", aipapi.NewStreamError("private-authority-code", "private-authority-message")},
		{"diagnostic cancellation", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease := &unavailableLeaseProvider{cause: tc.cause}
			var captured sync.Map
			ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unexpected backend output", &captured)
			ex.DefaultBackend = "stub"
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Concurrency: lease}
			handler := openresponses.NewHandler(openresponses.HandlerConfig{
				AllowUnauthenticated: true, Executor: ex, DefaultRouteSelector: "stub:gpt-4o",
			})
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi","store":false,"stream":true}`))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(w, req)

			assert.Equal(t, 503, w.Code, w.Body.String())
			assert.JSONEq(t, `{"error":{"type":"server_error","code":"policy_failure","message":"concurrency authority unavailable"}}`, w.Body.String())
			assert.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
			assert.Empty(t, w.Result().Header.Get("Retry-After"))
			assert.NotContains(t, w.Body.String(), "private-authority")
			assert.Equal(t, 1, lease.admissions)
			_, opened := captured.Load("last")
			assert.False(t, opened, "authority failure opened the backend")
		})
	}
}

// Preserve the existing local cancellation/timeout projection, not a provider diagnostic.
func TestAuthorityUnavailable_HTTPLiveContextTermination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		status int
		code   string
	}{
		{"cancel", context.Canceled, 400, "client_closed_request"},
		{"deadline", context.DeadlineExceeded, 504, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var captured sync.Map
				ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unexpected backend output", &captured)
				ex.DefaultBackend = "stub"
				ctx, cancel := context.WithCancel(t.Context())
				if tc.cause == context.DeadlineExceeded {
					cancel()
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				lease := &unavailableLeaseProvider{cause: tc.cause, admitHook: func(admitCtx context.Context) {
					if tc.cause == context.Canceled {
						cancel()
					}
					<-admitCtx.Done()
				}}
				ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Concurrency: lease}
				handler := openresponses.NewHandler(openresponses.HandlerConfig{
					AllowUnauthenticated: true, Executor: ex, DefaultRouteSelector: "stub:gpt-4o",
				})
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", strings.NewReader(`{"model":"gpt-4o","input":"hi","store":false,"stream":true}`)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				handler.ServeHTTP(w, req)
				assert.Equal(t, tc.status, w.Code, w.Body.String())
				var body struct{ Error struct{ Code string } }
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				assert.Equal(t, tc.code, body.Error.Code)
				assert.Equal(t, 1, lease.admissions)
				_, opened := captured.Load("last")
				assert.False(t, opened)
			})
		})
	}
}

func TestExecuteErrorWire_AuthorityDiagnosticPrecedence(t *testing.T) {
	unavailable := &authoritycoord.UnavailableError{Err: aipapi.NewStreamError("private-authority-code", "private-authority-message")}
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{"bare unavailable", unavailable, 500, `{"error":{"type":"server_error","code":"internal_error","message":"internal error"}}`},
		{"independent spend", errors.Join(unavailable, billing.ErrSpendLimitExceeded), 402, `{"error":{"type":"invalid_request_error","code":"insufficient_quota","message":"spend limit exceeded"}}`},
		{"independent legacy credit", errors.Join(unavailable, billingport.ErrInsufficientSpendable), 429, `{"error":{"type":"rate_limit_error","code":"insufficient_credit","message":"insufficient credit"}}`},
		{"genuine stream error", errors.Join(turnLimit(t, aipapi.LimitClassCaller, aipapi.LimitReasonRate), aipapi.NewStreamError("rate_limit_exceeded", "Rate limit exceeded")), 429, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Rate limit exceeded"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			require.NoError(t, (openresponses.WireErrors{}).WriteExecuteError(w, execerr.ClassifyExecute(tc.err)))
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.JSONEq(t, tc.body, w.Body.String())
			assert.Empty(t, w.Result().Header.Get("Retry-After"))
		})
	}
}

func TestLimitDenial_CommittedOpenResponsesHTTP(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cause         error
		event         *aipapi.Event
		code, message string
	}{
		{"limit", turnLimit(t, aipapi.LimitClassCaller, aipapi.LimitReasonRate), nil, "rate_limit_exceeded", "request rate limit reached; retry after 3s (estimated)"},
		{"host", turnLimit(t, aipapi.LimitClassOverload, aipapi.LimitReasonHostPressure), nil, "server_error", "host pressure: service unavailable; retry after 3s (estimated)"},
		{"upstream", aipapi.NewStreamError("rate_limit_exceeded", "private-provider-lease"), nil, "backend_error", "an internal system error occurred"},
		{"upstream canonical event", nil, &aipapi.Event{Kind: aipapi.EventError, ErrorCode: "rate_limit_exceeded", ErrorMessage: "request rate limit reached; private-provider-lease"}, "rate_limit_exceeded", "an internal system error occurred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := &streamingEventStream{events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "visible"}}, err: tc.cause}
			if tc.event != nil {
				stream.events = append(stream.events, *tc.event)
			}
			exec := &streamingExecutor{stream: stream}
			w := httptest.NewRecorder()
			newStreamingHandler(exec).ServeHTTP(w, streamingRequest(t.Context()))
			body := w.Body.String()
			assert.Equal(t, 200, w.Code)
			assert.Equal(t, "text/event-stream", w.Result().Header.Get("Content-Type"))
			assert.Empty(t, w.Header().Get("Retry-After"))
			assert.Equal(t, 1, strings.Count(body, "event: response.failed"), body)
			assert.Equal(t, 1, strings.Count(body, "data: [DONE]"), body)
			assert.NotContains(t, body, "response.completed")
			assert.NotContains(t, body, "private-provider-lease")
			_, payload, ok := strings.Cut(body, "event: response.failed\ndata: ")
			require.True(t, ok, body)
			payload, _, _ = strings.Cut(payload, "\n\n")
			assertFailedResponse(t, []byte(payload), tc.code, tc.message)
			assert.Contains(t, body, "visible")
			assert.Equal(t, 1, exec.calls)
			assert.Equal(t, 1, stream.closeCount())
		})
	}
}

func TestLimitDenial_WebSocketTurnSurvives(t *testing.T) {
	caller := turnLimit(t, aipapi.LimitClassCaller, aipapi.LimitReasonRate)
	host := turnLimit(t, aipapi.LimitClassOverload, aipapi.LimitReasonHostCapacity)
	firstRecv := &streamingEventStream{err: host}
	committed := &streamingEventStream{events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}, err: caller}
	exec := &wsTurnExecutor{errs: []error{caller}, streams: []aipapi.EventStream{nil, firstRecv, committed, fixedStream(aipapi.Event{Kind: aipapi.EventResponseStarted}, aipapi.Event{Kind: aipapi.EventMessageStarted}, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "new-turn"}, aipapi.Event{Kind: aipapi.EventResponseFinished})}}
	srv, _ := newWSTurnServer(t, exec, deterministicResponseMetadata{id: "resp_limit", now: time.Unix(1700001000, 0)}, nil)
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	const request = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	for _, tc := range []struct {
		status        int
		code, message string
	}{
		{429, "rate_limit_exceeded", "request rate limit reached"},
		{503, "server_is_overloaded", "host capacity exhausted"},
	} {
		wsText(t, conn, request)
		f := wsReadTextFrame(t, conn, 3*time.Second)
		code, param := wsErrorEnvelope(t, f)
		assert.Equal(t, float64(tc.status), f.data["status"])
		assert.Equal(t, tc.code, code)
		assert.Empty(t, param)
		assert.Contains(t, string(f.raw), tc.message)
		assert.Contains(t, string(f.raw), "estimated")
		assert.NotContains(t, string(f.raw), "private-provider-lease")
		assert.LessOrEqual(t, len(f.raw), 2048)
	}
	wsText(t, conn, request)
	frames := wsReadUntilTerminal(t, conn, 3*time.Second)
	require.Equal(t, 1, countFrameType(frames, "response.failed"), frameTypes(frames))
	assert.Zero(t, countFrameType(frames, "error"))
	last := frames[len(frames)-1]
	assertFailedResponse(t, last.raw, "rate_limit_exceeded", "request rate limit reached; retry after 3s (estimated)")
	assert.NotContains(t, string(last.raw), "private-provider-lease")
	wsText(t, conn, request)
	frames = wsReadUntilTerminal(t, conn, 3*time.Second)
	assert.True(t, containsDelta(frames, "new-turn"), frameTypes(frames))
	assert.Equal(t, 1, countFrameType(frames, "response.completed"))
	assert.Equal(t, 4, exec.count())
	assert.Equal(t, 1, firstRecv.closeCount())
	assert.Equal(t, 1, committed.closeCount())
}

func TestLimitDenial_BilledCostWebSocketTurn(t *testing.T) {
	d, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: "cost", Metric: aipapi.LimitMetricBilledCost, Unit: aipapi.LimitUnitMoneyNano, Currency: "USD",
		Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier, RollingSeconds: 3600, Advice: aipapi.LimitAdviceBudgetExhausted,
	})
	require.NoError(t, err)
	exec := &wsTurnExecutor{errs: []error{d, nil}, streams: []aipapi.EventStream{nil, successStream("later")}}
	srv, _ := newWSTurnServer(t, exec, deterministicResponseMetadata{id: "resp_cost", now: time.Unix(1700001000, 0)}, nil)
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	const request = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	wsText(t, conn, request)
	f := wsReadTextFrame(t, conn, 3*time.Second)
	code, _ := wsErrorEnvelope(t, f)
	assert.Equal(t, float64(429), f.data["status"])
	assert.Contains(t, []string{"rate_limit_exceeded", "insufficient_quota"}, code)
	for _, field := range []string{"currency=USD", "metric=billed_cost", "unit=money_nano", "rolling=3600s", "scope=user", "origin=tenant_tier"} {
		assert.Contains(t, string(f.raw), field)
	}
	assert.NotContains(t, string(f.raw), "retry after")
	wsText(t, conn, request)
	assert.True(t, containsDelta(wsReadUntilTerminal(t, conn, 3*time.Second), "later"))
}

func TestLimitDenial_WebSocketEvictsContinuationParent(t *testing.T) {
	exec := &wsTurnExecutor{
		errs:    []error{nil, turnLimit(t, aipapi.LimitClassCaller, aipapi.LimitReasonRate), nil},
		streams: []aipapi.EventStream{successStream("one"), nil, successStream("independent")},
	}
	srv, _ := newWSContinuationServer(t, exec, &seqIDs{now: time.Unix(1_700_004_400, 0)}, defaultLocalContinuation())
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","input":"one"}`)
	parent := wsResponseID(t, wsReadUntilTerminal(t, conn, 3*time.Second))
	continuation := `{"type":"response.create","model":"gpt-4o","previous_response_id":"` + parent + `","input":"two"}`
	wsText(t, conn, continuation)
	denied := wsReadTextFrame(t, conn, 3*time.Second)
	code, param := wsErrorEnvelope(t, denied)
	assert.Equal(t, "rate_limit_exceeded", code)
	assert.Empty(t, param)
	assert.Equal(t, float64(429), denied.data["status"])
	assert.NotContains(t, string(denied.raw), "private-provider-lease")

	wsText(t, conn, continuation)
	missing := wsReadTextFrame(t, conn, 3*time.Second)
	code, _ = wsErrorEnvelope(t, missing)
	assert.Equal(t, "previous_response_not_found", code)
	assert.Equal(t, 2, exec.count(), "evicted parent must not reach executor")

	wsText(t, conn, `{"type":"response.create","model":"gpt-4o","input":"independent"}`)
	frames := wsReadUntilTerminal(t, conn, 3*time.Second)
	assert.True(t, containsDelta(frames, "independent"), frameTypes(frames))
	assert.Equal(t, 1, countFrameType(frames, "response.completed"))
	assert.Zero(t, countFrameType(frames, "error"))
	assert.Equal(t, 3, exec.count())
}

func assertFailedResponse(t *testing.T, payload []byte, code, message string) {
	t.Helper()
	var failed struct {
		Type     string
		Response struct {
			Status string
			Error  struct{ Code, Message string }
		}
	}
	require.NoError(t, json.Unmarshal(payload, &failed))
	assert.Equal(t, "response.failed", failed.Type)
	assert.Equal(t, "failed", failed.Response.Status)
	assert.Equal(t, code, failed.Response.Error.Code)
	assert.Equal(t, message, failed.Response.Error.Message)
}
