package frontendpipe_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/systemone"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func limitRefusal(t testing.TB, d aipapi.LimitDenialDetails) error {
	t.Helper()
	err, createErr := aipapi.NewLimitDenialError(d)
	require.NoError(t, createErr)
	return fmt.Errorf("private-lease-token: %w", err)
}

func fullLimitDetails() aipapi.LimitDenialDetails {
	return aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: strings.Repeat("id", 32), Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitCacheWriteTokens,
		Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginExistingAuthority,
		CalendarPeriod: aipapi.LimitCalendarYear, Timezone: strings.Repeat("T", 64),
		Threshold: math.MaxInt64, ThresholdPresent: true, Observed: math.MaxInt64, ObservedPresent: true,
		MeasurementQuality: aipapi.LimitMeasurementEstimated, RetryAfterSeconds: 86400, RetryEstimated: true,
		Advice: aipapi.LimitAdviceBudgetExhausted,
	}
}

func costLimitDetails() aipapi.LimitDenialDetails {
	return aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "monthly-cost", Metric: aipapi.LimitMetricBilledCost, Unit: aipapi.LimitUnitMoneyNano,
		Currency: "USD", Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier,
		CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: "Europe/Warsaw",
		Threshold: math.MaxInt64, ThresholdPresent: true, Observed: math.MaxInt64, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact,
		Advice: aipapi.LimitAdviceBudgetExhausted,
	}
}

func nativeLimitWriters() []struct {
	name string
	wire frontendpipe.WireErrors
} {
	return []struct {
		name string
		wire frontendpipe.WireErrors
	}{
		{"openai", frontendpipe.OpenAIWire{}},
		{"anthropic", anthropic.WireErrors{}},
		{"gemini", gemini.WireErrors{}},
		{"openresponses", openresponses.WireErrors{}},
		{"systemone", systemone.WireErrors{}},
	}
}

// OpenAI error codes: https://platform.openai.com/docs/guides/error-codes
// Anthropic errors: https://platform.claude.com/docs/en/api/errors (intentional local 503, #2469).
// Google RPC ErrorDetails: https://github.com/googleapis/googleapis/blob/master/google/rpc/error_details.proto
// Open Responses error categories: https://www.openresponses.org/specification#errors
func TestLimitDenial_NativeHTTP(t *testing.T) {
	budget := limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Advice: aipapi.LimitAdviceBudgetExhausted})
	for _, family := range nativeLimitWriters() {
		t.Run(family.name, func(t *testing.T) {
			for _, tc := range []struct {
				name                                     string
				err                                      error
				status                                   int
				retry, hint                              string
				message                                  string
				openai, anthropic, gemini, openresponses string
			}{
				{"rate", limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate, RetryAfterSeconds: 3}), 429, "3", "", "request rate limit reached", "rate_limit_error/rate_limit_exceeded", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/rate_limit_exceeded"},
				{"budget", limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Advice: aipapi.LimitAdviceBudgetExhausted}), 429, "", "false", "budget", "insufficient_quota/insufficient_quota", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/insufficient_quota"},
				{"attribution", limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project", Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier, AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry}), 429, "", "false", "attach trusted project attribution", "rate_limit_error/attribution_required", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/attribution_required"},
				{"billed cost", limitRefusal(t, costLimitDetails()), 429, "", "false", "currency=USD", "insufficient_quota/insufficient_quota", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/insufficient_quota"},
				{"host", limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostCapacity, RetryAfterSeconds: 4, RetryEstimated: true, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "private-host", ThresholdPresent: true, Threshold: 77}), 503, "4", "", "host capacity exhausted", "service_unavailable_error/server_is_overloaded", "api_error", "UNAVAILABLE", "server_error/server_is_overloaded"},
				{"full", limitRefusal(t, fullLimitDetails()), 429, "86400", "", strings.Repeat("id", 32), "insufficient_quota/insufficient_quota", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/insufficient_quota"},
				{"absent or rejected", limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency, PublicLimitID: "private-rule", ThresholdPresent: true, Threshold: 1, RetryAfterSeconds: 86401}), 429, "", "", "active request limit reached", "rate_limit_error/rate_limit_exceeded", "rate_limit_error", "RESOURCE_EXHAUSTED", "too_many_requests/rate_limit_exceeded"},
				{"credit", errors.Join(budget, billing.ErrInsufficientFunds), 429, "", "", "insufficient credit", "insufficient_quota/insufficient_quota", "invalid_request_error", "RESOURCE_EXHAUSTED", "rate_limit_error/insufficient_credit"},
				{"spend", errors.Join(budget, billing.ErrSpendLimitExceeded), 402, "", "", "spend limit exceeded", "insufficient_quota/insufficient_quota", "invalid_request_error", "RESOURCE_EXHAUSTED", "invalid_request_error/insufficient_quota"},
				{"billing down", errors.Join(budget, billing.ErrAccountingUnavailable), 503, "", "", "billing unavailable", "api_error/", "api_error", "UNAVAILABLE", "server_error/billing_unavailable"},
				{"upstream throttle", execbackend.ErrResourceExhausted, 429, "", "", execbackend.ErrResourceExhausted.Error(), "rate_limit_error/rate_limit_exceeded", "rate_limit_error", "RESOURCE_EXHAUSTED", "server_error/internal_error"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					w := httptest.NewRecorder()
					require.NoError(t, family.wire.WriteExecuteError(w, execerr.ClassifyExecute(tc.err)))
					status := tc.status
					if family.name == "gemini" && tc.name == "spend" {
						status = 429
					}
					assert.Equal(t, status, w.Code, w.Body.String())
					assert.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
					assert.Equal(t, tc.retry, w.Result().Header.Get("Retry-After"))
					hint := ""
					if family.name == "openai" || family.name == "anthropic" {
						hint = tc.hint
					}
					assert.Equal(t, hint, w.Result().Header.Get("x-should-retry"))
					assert.LessOrEqual(t, w.Body.Len(), 2048)
					for _, secret := range []string{"private-lease-token", "private-rule", "private-host"} {
						assert.NotContains(t, w.Body.String(), secret)
					}
					var body struct {
						Type   string `json:"type"`
						Detail string `json:"detail"`
						Error  struct {
							Message, Type, Status string
							Code                  any
						} `json:"error"`
					}
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
					message := body.Error.Message
					switch family.name {
					case "openai", "openresponses":
						wantType, wantCode, _ := strings.Cut(tc.openai, "/")
						if family.name == "openresponses" {
							wantType, wantCode, _ = strings.Cut(tc.openresponses, "/")
						}
						assert.Equal(t, wantType, body.Error.Type)
						if wantCode == "" {
							assert.Nil(t, body.Error.Code)
						} else {
							assert.Equal(t, wantCode, body.Error.Code)
						}

					case "anthropic":
						assert.Equal(t, "error", body.Type)
						assert.Equal(t, tc.anthropic, body.Error.Type)
					case "gemini":
						assert.Equal(t, tc.gemini, body.Error.Status)
						assert.Equal(t, float64(status), body.Error.Code)
					case "systemone":
						message = body.Detail
					}
					wantMessage := tc.message
					if family.name == "openresponses" && tc.name == "upstream throttle" {
						wantMessage = "internal error" // existing OpenResponses mapping
					}
					assert.Contains(t, message, wantMessage)
					assert.LessOrEqual(t, len(message), 256)
					if tc.name == "billed cost" {
						for _, part := range []string{"limit=monthly-cost", "metric=billed_cost", "unit=money_nano", "scope=user", "origin=tenant_tier", "calendar=month Europe/Warsaw"} {
							assert.Contains(t, message, part)
						}
						assert.NotContains(t, w.Body.String(), "RetryInfo")
						if family.name == "gemini" {
							assert.Contains(t, w.Body.String(), `"currency":"USD"`)
						}
					}
				})
			}
		})
	}
}

func TestLimitDenial_GoogleDetails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		details   aipapi.LimitDenialDetails
		wantQuota bool
		wantValue any
		wantID    string
	}{
		{"authorized zero", aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Scope: aipapi.LimitScopeSharedPool, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "public-quota", Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens, ThresholdPresent: true, Threshold: 0, ObservedPresent: true, Observed: 0, MeasurementQuality: aipapi.LimitMeasurementExact, RetryAfterSeconds: 3}, true, "0", "public-quota"},
		{"coarse preauth", aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Scope: aipapi.LimitScopeKey, PublicLimitID: "private-rule", Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens, ThresholdPresent: true, Threshold: 9, ObservedPresent: true, Observed: 3, MeasurementQuality: aipapi.LimitMeasurementExact}, true, nil, ""},
		{"host always coarse", aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostCapacity, Disclosure: aipapi.LimitDisclosureScoped, Scope: aipapi.LimitScopeHost, PublicLimitID: "private-rule", Unit: aipapi.LimitUnitActiveRequests, ThresholdPresent: true, Threshold: 9, RetryAfterSeconds: 3}, false, nil, ""},
		{"full bound", fullLimitDetails(), true, "9223372036854775807", strings.Repeat("id", 32)},
		{"attribution", aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project", Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier, AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry}, true, nil, "unattributed_project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			require.NoError(t, (gemini.WireErrors{}).WriteExecuteError(w, execerr.ClassifyExecute(limitRefusal(t, tc.details))))
			var body struct {
				Error struct{ Details []map[string]any }
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.NotEmpty(t, body.Error.Details)
			assert.LessOrEqual(t, len(body.Error.Details), 3)
			assert.LessOrEqual(t, w.Body.Len(), 2048)
			seen := map[string]map[string]any{}
			for _, detail := range body.Error.Details {
				typ, ok := detail["@type"].(string)
				require.True(t, ok)
				require.NotContains(t, seen, typ)
				seen[typ] = detail
			}
			quota, gotQuota := seen["type.googleapis.com/google.rpc.QuotaFailure"]
			assert.Equal(t, tc.wantQuota, gotQuota)
			if tc.wantQuota {
				violations, ok := quota["violations"].([]any)
				require.True(t, ok)
				require.Len(t, violations, 1)
				v, ok := violations[0].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, string(tc.details.Scope), v["subject"])
				if tc.details.Metric != "" {
					assert.Equal(t, string(tc.details.Metric), v["quotaMetric"])
				}
				assert.Equal(t, tc.wantValue, v["quotaValue"])
				if tc.wantID == "" {
					assert.NotContains(t, v, "quotaId")
				} else {
					assert.Equal(t, tc.wantID, v["quotaId"])
				}
				assert.NotContains(t, v, "quotaDimensions")
			}
			info := seen["type.googleapis.com/google.rpc.ErrorInfo"]
			assert.Equal(t, "aiproxer", info["domain"])
			assert.Equal(t, strings.ToUpper(string(tc.details.Reason)), info["reason"])
			metadata, ok := info["metadata"].(map[string]any)
			require.True(t, ok)
			assert.LessOrEqual(t, len(metadata), 12)
			if tc.wantValue == nil {
				assert.NotContains(t, metadata, "observed")
				assert.NotContains(t, w.Body.String(), "private-rule")
			}
			if tc.name == "attribution" {
				assert.Equal(t, "do_not_retry", metadata["advice"])
				assert.NotContains(t, w.Body.String(), "RetryInfo")
			}
			if tc.name == "authorized zero" {
				assert.Equal(t, "0", metadata["observed"])
				assert.Equal(t, "exact", metadata["measurement_quality"])
			}
			if tc.name == "full bound" {
				assert.Equal(t, "9223372036854775807", metadata["observed"])
				assert.Equal(t, "estimated", metadata["measurement_quality"])
				assert.Equal(t, "year", metadata["calendar_period"])
				assert.Equal(t, tc.details.Timezone, metadata["timezone"])
				assert.Equal(t, "existing_authority", metadata["origin"])
				assert.Equal(t, "true", metadata["retry_estimated"])
			}
			retry := seen["type.googleapis.com/google.rpc.RetryInfo"]
			if tc.details.RetryAfterSeconds == 0 {
				assert.Nil(t, retry)
			} else {
				assert.Equal(t, fmt.Sprintf("%ds", tc.details.RetryAfterSeconds), retry["retryDelay"])
			}
		})
	}
}

func TestLimitDenial_CollectKeepsFinalStatus(t *testing.T) {
	for _, details := range []aipapi.LimitDenialDetails{{Class: aipapi.LimitClassCaller, RetryAfterSeconds: 3}, {Class: aipapi.LimitClassOverload, RetryAfterSeconds: 3}} {
		t.Run(string(details.Class), func(t *testing.T) {
			cause := limitRefusal(t, details)
			if details.Class == aipapi.LimitClassCaller {
				// The real corrective replacement denial retains its upstream failure identity.
				cause = errors.Join(&aipapi.UpstreamFailureError{
					Phase: aipapi.PhasePreOutput, Recoverable: true, CandidateKey: "private-candidate",
				}, cause)
			}
			es := &rejectFirstRecvStream{err: cause}
			exec := &countingStreamExec{stream: es}
			spec := nonStreamRejectSpec(exec, frontendpipe.OpenAIWire{})
			log := &callIDLogHandler{}
			spec.Log = slog.New(log)
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, rec, httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader(`{}`)))
			want := 429
			if details.Class == aipapi.LimitClassOverload {
				want = 503
			}
			assert.Equal(t, want, rec.Code, rec.Body.String())
			assert.Equal(t, "3", rec.Result().Header.Get("Retry-After"))
			assert.NotContains(t, rec.Body.String(), "private-candidate")
			assert.Equal(t, 1, exec.calls)
			assert.Equal(t, 1, es.closes)
			_, logged := log.errorRecord("non-stream encode failed")
			assert.False(t, logged)
		})
	}
}

func TestLimitDenial_InformationalResponseDoesNotCommit(t *testing.T) {
	denial := limitRefusal(t, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate, RetryAfterSeconds: 3})
	seen := make(chan struct{})
	exec := &limitHoldaliveExec{hookExec: hookExec{err: denial}, ready: seen}
	spec := testSpec(&exec.hookExec, &hookWire{})
	spec.Exec = exec
	log := &callIDLogHandler{}
	spec.Log = slog.New(log)
	spec.PreRequestKeepalive = aipsdk.FrontendKeepaliveConfig{Enabled: true, Interval: time.Millisecond}
	spec.Wire = frontendpipe.OpenAIWire{}
	spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		return &frontendpipe.Decoded{Call: validCall(), Stream: true}, nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { frontendpipe.ServeHTTP(&spec, w, r) }))
	defer server.Close()
	var statuses []int
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		statuses = append(statuses, code)
		if len(statuses) == 1 {
			close(seen)
		}
		return nil
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/x", strings.NewReader(`{}`))
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, statuses, 102)
	assert.Equal(t, 429, resp.StatusCode, string(body))
	assert.Equal(t, "3", resp.Header.Get("Retry-After"))
	_, logged := log.errorRecord("execute failed")
	assert.False(t, logged)
}

type limitHoldaliveExec struct {
	hookExec
	ready <-chan struct{}
}

func (e *limitHoldaliveExec) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	select {
	case <-e.ready:
		return e.hookExec.Execute(ctx, call)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestLimitDenial_CommittedNativeStream(t *testing.T) {
	for _, family := range []struct {
		name       string
		write      func(context.Context, http.ResponseWriter, *aipapi.Call, aipapi.EventStream) error
		terminal   string
		forbidden  string
		budgetCode string
		attrCode   string
		hostCode   string
	}{
		{"chat", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return openailegacy.WriteStreamSSE(ctx, w, c, s, openailegacy.EncodeOptions{})
		}, `"error":`, `"finish_reason":"stop"`, `"code":"insufficient_quota"`, `"code":"attribution_required"`, `"code":"server_is_overloaded"`},
		{"responses", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return openairesponses.WriteStreamSSE(ctx, w, c, s, openairesponses.EncodeOptions{})
		}, "event: response.failed", "event: response.completed", `"code":"rate_limit_exceeded"`, `"code":"rate_limit_exceeded"`, `"code":"server_error"`},
		{"anthropic", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return anthropic.WriteStreamSSE(ctx, w, c, s, anthropic.EncodeOptions{})
		}, "event: error", "event: message_stop", `"type":"rate_limit_error"`, `"type":"rate_limit_error"`, `"type":"api_error"`},
		{"gemini", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return gemini.WriteStreamSSE(ctx, w, c, s, gemini.EncodeOptions{})
		}, `"error":`, `"finishReason":"STOP"`, `"status":"RESOURCE_EXHAUSTED"`, `"status":"RESOURCE_EXHAUSTED"`, `"status":"UNAVAILABLE"`},
	} {
		t.Run(family.name, func(t *testing.T) {
			for _, tc := range []struct {
				details       aipapi.LimitDenialDetails
				code, message string
			}{
				{aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Advice: aipapi.LimitAdviceBudgetExhausted}, family.budgetCode, "budget"},
				{aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project", Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier, AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry}, family.attrCode, "attach trusted project attribution"},
				{aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostCapacity, RetryAfterSeconds: 3}, family.hostCode, "host capacity exhausted"},
			} {
				w := httptest.NewRecorder()
				call := &aipapi.Call{Route: aipapi.RouteIntent{Selector: "stub:model"}}
				cause := limitRefusal(t, tc.details)
				es := &operatorFailureStream{events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "visible"}}, cause: cause}
				assert.ErrorIs(t, family.write(t.Context(), w, call, es), cause)
				body := w.Body.String()
				assert.Equal(t, 200, w.Code)
				wantContentType := "text/event-stream; charset=utf-8"
				if family.name == "gemini" {
					wantContentType = "text/event-stream"
				}
				assert.Equal(t, wantContentType, w.Result().Header.Get("Content-Type"))
				assert.Empty(t, w.Header().Get("Retry-After"))
				assert.Empty(t, w.Header().Get("x-should-retry"))
				assert.Equal(t, 1, strings.Count(body, family.terminal), body)
				assert.Contains(t, body, tc.code)
				assert.Contains(t, body, tc.message)
				assert.Contains(t, body, "visible")
				assert.NotContains(t, body, family.forbidden)
				assert.NotContains(t, body, "private-lease-token")
			}
		})
	}
}

func BenchmarkLimitDenial_Wire(b *testing.B) {
	for _, family := range nativeLimitWriters() {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"policy_control", aipapi.ErrPolicyDenied},
			{"coarse", limitRefusal(b, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate})},
			{"full", limitRefusal(b, fullLimitDetails())},
			{"host", limitRefusal(b, aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure, RetryAfterSeconds: 3})},
		} {
			b.Run(family.name+"/"+tc.name, func(b *testing.B) {
				log := slog.New(slog.NewJSONHandler(io.Discard, nil))
				b.ReportAllocs()
				for b.Loop() {
					w := httptest.NewRecorder()
					out := execerr.ClassifyExecute(tc.err)
					if execerr.ShouldLogExecuteError(out) {
						log.Error("execute failed", "error", out.Err)
					}
					if err := family.wire.WriteExecuteError(w, out); err != nil || w.Code != out.Status || w.Body.Len() == 0 || w.Body.Len() > 2048 {
						b.Fatalf("invalid response: %d %s %v", w.Code, w.Body, err)
					}
				}
			})
		}
	}
}
