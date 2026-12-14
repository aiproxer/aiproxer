package execerr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/limitdenial"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyExecute_LimitDenial(t *testing.T) {
	for _, tc := range []struct {
		name    string
		details aipapi.LimitDenialDetails
		status  int
		message string
	}{
		{"coarse", aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate}, 429, "request rate limit reached"},
		{"invalid detail", aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: "private-rule", PublicLimitID: "private-rule"}, 429, "request limit reached"},
		{"overload", aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure}, 503, "host pressure: service unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denial, err := aipapi.NewLimitDenialError(tc.details)
			require.NoError(t, err)
			wrapped := fmt.Errorf("private-token: %w", denial)
			out := ClassifyExecute(wrapped)
			assert.Equal(t, KindLimitDenied, out.Kind)
			assert.Equal(t, tc.status, out.Status)
			assert.Equal(t, tc.message, out.Message)
			require.NotNil(t, out.LimitDenial)
			assert.Equal(t, denial.Details(), out.LimitDenial.Details())
			assert.Same(t, wrapped, out.Err)
			assert.False(t, ShouldLogExecuteError(out))
		})
	}
	assert.Equal(t, KindInternalError, ClassifyExecute(new(aipapi.LimitDenialError)).Kind)
}

func TestClassifyExecute_LimitMessageIsBounded(t *testing.T) {
	id := strings.Repeat("id", 32)
	d, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: id, Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitCacheWriteTokens,
		Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginExistingAuthority,
		CalendarPeriod: aipapi.LimitCalendarYear, Timezone: strings.Repeat("T", 64),
		Threshold: math.MaxInt64, ThresholdPresent: true, Observed: math.MaxInt64, ObservedPresent: true,
		MeasurementQuality: aipapi.LimitMeasurementEstimated, Advice: aipapi.LimitAdviceBudgetExhausted,
		RetryAfterSeconds: 86400, RetryEstimated: true,
	})
	require.NoError(t, err)
	out := ClassifyExecute(fmt.Errorf("private-cause: %w", d))
	assert.Equal(t, 429, out.Status)
	assert.LessOrEqual(t, len(out.Message), 256)
	for _, fragment := range []string{id, "budget", "estimated", "86400"} {
		assert.Contains(t, out.Message, fragment)
	}
	assert.NotContains(t, out.Message, "private-cause")
}

// The billed-cost mandatory fields must exactly fill the wire bound at the
// producer's boundary: the limitdenial overhead constant, plus the variable
// scope, window, currency and public ID sized here, renders to precisely
// MaxClientMessageBytes with no mandatory fragment dropped. Any drift
// between the renderer labels and the canonical overhead breaks this test.
func TestClassifyExecute_BilledCostMandatoryMessageFitsBound(t *testing.T) {
	const currency = "0123456789ABCDEF"
	timezone := strings.Repeat("T", 64)
	windowBytes := len("; calendar= ") + len(aipapi.LimitCalendarMonth) + len(timezone)
	idLen := aipapi.MaxClientMessageBytes - limitdenial.BilledCostOverheadBytes - len(aipapi.LimitScopeSharedPool) - windowBytes - len(currency)
	require.Positive(t, idLen)
	id := strings.Repeat("i", idLen)
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: id, Metric: aipapi.LimitMetricBilledCost, Unit: aipapi.LimitUnitMoneyNano,
		Currency: currency, Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginTenantTier,
		CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: timezone,
		Advice: aipapi.LimitAdviceBudgetExhausted,
	})
	require.NoError(t, err)
	out := ClassifyExecute(denial)
	assert.Equal(t, KindLimitDenied, out.Kind)
	assert.Equal(t, aipapi.MaxClientMessageBytes, len(out.Message))
	for _, fragment := range []string{
		"usage quota exceeded; budget exhausted",
		"; limit=" + id,
		"; metric=billed_cost",
		"; scope=shared_pool",
		"; unit=money_nano",
		"; currency=" + currency,
		"; calendar=month " + timezone,
		"; origin=tenant_tier",
		"; contact administrator",
	} {
		assert.Contains(t, out.Message, fragment)
	}
}

// A rolling window at every token cap renders all mandatory billed-cost
// fields in exactly 255 bytes (the 256 bound is unreachable with capped
// tokens); the rendered length must agree with the producer measurer.
func TestClassifyExecute_BilledCostRollingMessageFitsBound(t *testing.T) {
	t.Parallel()
	const currency = "0123456789ABCDEF"
	id := strings.Repeat("i", 64)
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: id, Metric: aipapi.LimitMetricBilledCost, Unit: aipapi.LimitUnitMoneyNano,
		Currency: currency, Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginTenantTier,
		RollingSeconds: 31622400,
		Advice:         aipapi.LimitAdviceBudgetExhausted,
	})
	require.NoError(t, err)
	out := ClassifyExecute(denial)
	assert.Equal(t, KindLimitDenied, out.Kind)
	assert.Equal(t, 255, len(out.Message))
	assert.Equal(t, len(out.Message), limitdenial.BilledCostMandatoryBytes("shared_pool", 31622400, "", "", id, currency))
	for _, fragment := range []string{
		"usage quota exceeded; budget exhausted",
		"; limit=" + id,
		"; metric=billed_cost",
		"; scope=shared_pool",
		"; unit=money_nano",
		"; currency=" + currency,
		"; rolling=31622400s",
		"; origin=tenant_tier",
		"; contact administrator",
	} {
		assert.Contains(t, out.Message, fragment)
	}
}

func TestClassifyExecute_LimitMessageNamesModelScope(t *testing.T) {
	t.Parallel()
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: "opus-tokens", Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeUser, ModelScope: "opus", Origin: aipapi.LimitOriginTenantTier,
		CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: "UTC", Threshold: 100, ThresholdPresent: true,
	})
	require.NoError(t, err)
	out := ClassifyExecute(fmt.Errorf("private-tenant: %w", denial))
	assert.Equal(t, KindLimitDenied, out.Kind)
	assert.Contains(t, out.Message, "; model_scope=opus")
	assert.NotContains(t, out.Message, "private-tenant")
}

// A missing-attribution refusal must tell the caller which trusted
// dimension to attach, in bounded words, without leaking scope values.
func TestClassifyExecute_LimitMessageAttributionGuidance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		details aipapi.LimitDenialDetails
		want    string
	}{
		{"project dimension", aipapi.LimitDenialDetails{
			Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
			Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project",
			Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier,
			AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry,
		}, "attach trusted project attribution"},
		{"cost center in words", aipapi.LimitDenialDetails{
			Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
			Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_cost_center",
			Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier,
			AttributionDimension: aipapi.LimitAttributionCostCenter, Advice: aipapi.LimitAdviceDoNotRetry,
		}, "attach trusted cost center attribution"},
		{"coarse without dimension", aipapi.LimitDenialDetails{
			Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
			Advice: aipapi.LimitAdviceDoNotRetry,
		}, "attach trusted attribution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denial, err := aipapi.NewLimitDenialError(tc.details)
			require.NoError(t, err)
			out := ClassifyExecute(fmt.Errorf("private-tenant: %w", denial))
			assert.Equal(t, KindLimitDenied, out.Kind)
			assert.Equal(t, 429, out.Status)
			assert.Contains(t, out.Message, "trusted attribution required")
			assert.Contains(t, out.Message, tc.want)
			assert.LessOrEqual(t, len(out.Message), 256)
			assert.NotContains(t, out.Message, "private-tenant")
			assert.NotContains(t, out.Message, "budget exhausted")
			assert.NotContains(t, out.Message, "retry after")
			if tc.details.AttributionDimension == "" {
				assert.NotContains(t, out.Message, "attach trusted project")
			}
		})
	}
}

func TestClassifyExecute_LimitDoesNotOverrideFailures(t *testing.T) {
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota})
	require.NoError(t, err)
	unavailable := &authoritycoord.UnavailableError{ProviderID: "private-provider", Err: denial}
	for _, tc := range []struct {
		name    string
		err     error
		kind    Kind
		status  int
		message string
	}{
		{"unavailable wraps limit", unavailable, KindInternalError, 500, InternalWireMessage},
		{"unavailable wraps policy", &authoritycoord.UnavailableError{Err: aipapi.ErrPolicyDenied}, KindInternalError, 500, InternalWireMessage},
		{"unavailable wraps provider message", &authoritycoord.UnavailableError{Err: aipapi.NewPolicyFailureError("provider", "", "", "", "private-diagnostic-message", denial)}, KindInternalError, 500, InternalWireMessage},
		{"attempt unavailable", aipapi.NewPolicyFailureError("attempt", "", "", "", "usage authority unavailable", unavailable), KindPolicyFailure, 503, "usage authority unavailable"},
		{"direct unavailable", aipapi.NewPolicyFailureError("attempt", "", "", "", "usage authority unavailable", denial), KindPolicyFailure, 503, "usage authority unavailable"},
		{"malformed", aipapi.NewPolicyMalformedError("attempt", "", "", "", "", denial), KindPolicyMalformed, 500, PolicyMalformedWireMessage},
		{"failure with diagnostic cancellation", aipapi.NewPolicyFailureError("attempt", "", "", "", "usage authority unavailable", errors.Join(denial, context.Canceled)), KindPolicyFailure, 503, "usage authority unavailable"},
		{"malformed with diagnostic deadline", aipapi.NewPolicyMalformedError("attempt", "", "", "", "invalid authority decision", errors.Join(denial, context.DeadlineExceeded)), KindPolicyMalformed, 500, "invalid authority decision"},
		{"direct unavailable wraps policy", aipapi.NewPolicyFailureError("attempt", "", "", "", "usage authority unavailable", aipapi.ErrPolicyDenied), KindPolicyFailure, 503, "usage authority unavailable"},
		{"conflict", aipapi.NewPolicyDeniedError("attempt", "", "", "", "request denied by usage authority", errors.Join(usagelimit.ErrReservationConflict, denial)), KindPolicyDenied, 403, "request denied by usage authority"},
		{"raw conflict", errors.Join(usagelimit.ErrReservationConflict, denial), KindInternalError, 500, InternalWireMessage},
		{"canceled", errors.Join(context.Canceled, denial), KindInternalError, 500, InternalWireMessage},
		{"deadline", errors.Join(context.DeadlineExceeded, denial), KindInternalError, 500, InternalWireMessage},
		{"operator", errors.Join(denial, leglifecycle.ErrOperatorTerminated), KindOperatorTerminated, 500, "call terminated by operator"},
		{"credit", errors.Join(denial, billing.ErrInsufficientFunds), KindBillingDenied, 429, InsufficientCreditWireMessage},
		{"frozen", errors.Join(denial, billing.ErrAccountFrozen), KindBillingDenied, 429, InsufficientCreditWireMessage},
		{"accounting", errors.Join(denial, billing.ErrAccountingUnavailable), KindBillingUnavailable, 503, BillingUnavailableWireMessage},
		{"spend", errors.Join(unavailable, billing.ErrSpendLimitExceeded), KindSpendLimitDenied, 402, SpendLimitExceededWireMessage},
		{"legacy credit", errors.Join(denial, billingport.ErrInsufficientSpendable), KindBillingDenied, 429, InsufficientCreditWireMessage},
		{"legacy not ready", errors.Join(denial, billingport.ErrAccountNotReady), KindBillingDenied, 429, InsufficientCreditWireMessage},
		{"legacy store", errors.Join(unavailable, billingport.ErrBillingStoreUnavailable), KindBillingUnavailable, 503, BillingUnavailableWireMessage},
		{"legacy store with diagnostic throttle", errors.Join(&authoritycoord.UnavailableError{Err: execbackend.ErrResourceExhausted}, billingport.ErrBillingStoreUnavailable), KindBillingUnavailable, 503, BillingUnavailableWireMessage},
		{"spend with diagnostic model", errors.Join(&authoritycoord.UnavailableError{Err: &routing.ModelNotFoundError{Model: "private-model"}}, billing.ErrSpendLimitExceeded), KindSpendLimitDenied, 402, SpendLimitExceededWireMessage},
		{"upstream throttle", execbackend.ErrResourceExhausted, KindBackendRateLimited, 429, execbackend.ErrResourceExhausted.Error()},
		{"policy denied", aipapi.ErrPolicyDenied, KindPolicyDenied, 403, PolicyDeniedWireMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := ClassifyExecute(fmt.Errorf("private-cause: %w", tc.err))
			assert.Equal(t, tc.kind, out.Kind)
			assert.Nil(t, out.LimitDenial)
			assert.Equal(t, tc.status, out.Status)
			assert.Equal(t, tc.message, out.Message)
		})
	}
}

func TestClassifyExecute_UnavailableAuthorityDiagnosticCauses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"upstream throttle", execbackend.ErrResourceExhausted},
		{"upstream permission", execbackend.ErrUpstreamPermissionDenied},
		{"upstream authentication", execbackend.ErrUpstreamAuthentication},
		{"model", &routing.ModelNotFoundError{Model: "private-model"}},
		{"operator", leglifecycle.ErrOperatorTerminated},
		{"session", aipapi.ErrSessionDenial},
		{"policy failure", aipapi.NewPolicyFailureError("provider", "", "", "", "private-diagnostic-message", nil)},
		{"policy malformed", aipapi.NewPolicyMalformedError("provider", "", "", "", "private-diagnostic-message", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("request authority: %w", &authoritycoord.UnavailableError{Err: tc.cause})
			out := ClassifyExecute(err)
			assert.Equal(t, KindInternalError, out.Kind)
			assert.Equal(t, 500, out.Status)
			assert.Equal(t, InternalWireMessage, out.Message)
			assert.Nil(t, out.LimitDenial)
			assert.Same(t, err, out.Err)
		})
	}
}
