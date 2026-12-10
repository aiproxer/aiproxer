package aipapi_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestLimitDenialError_ClassAndSnapshot(t *testing.T) {
	details := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "public-1",
	}
	refusal, err := aipapi.NewLimitDenialError(details)
	require.NoError(t, err)
	details.PublicLimitID = "different"
	wrapped := fmt.Errorf("outer secret: %w", refusal)
	got, ok := errors.AsType[*aipapi.LimitDenialError](wrapped)
	require.True(t, ok)
	require.ErrorIs(t, wrapped, aipapi.ErrPolicyDenied)
	require.True(t, aipapi.IsPolicyDecisionError(wrapped))
	require.Equal(t, "usage quota exceeded", got.Error())
	snapshot := got.Details()
	require.Equal(t, "public-1", snapshot.PublicLimitID)
	snapshot.PublicLimitID = "changed"
	require.Equal(t, "public-1", got.Details().PublicLimitID)

	invalid, validationErr := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: "secret-class"})
	require.Nil(t, invalid)
	require.Error(t, validationErr)
	require.NotContains(t, validationErr.Error(), "secret-class")
	require.False(t, aipapi.IsPolicyDecisionError(validationErr))
	_, ok = errors.AsType[*aipapi.LimitDenialError](validationErr)
	require.False(t, ok)
	require.NotErrorIs(t, new(aipapi.LimitDenialError), aipapi.ErrPolicyDenied)
}

// An unscoped denial keeps the pre-model-scope JSON shape: ModelScope is
// absent, not an empty string. A family-scoped denial carries it.
func TestLimitDenialError_ModelScopeJSONPresence(t *testing.T) {
	coarse, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeUser, ModelScope: "opus",
	})
	require.NoError(t, err)
	require.Empty(t, coarse.Details().ModelScope)
	encoded, err := json.Marshal(coarse.Details())
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"ModelScope"`)

	scoped, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "opus-tokens",
		Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeUser, ModelScope: "opus", Origin: aipapi.LimitOriginTenantTier,
		CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: "UTC",
	})
	require.NoError(t, err)
	require.Equal(t, "opus", scoped.Details().ModelScope)
	encoded, err = json.Marshal(scoped.Details())
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"ModelScope":"opus"`)
}

func TestLimitDenialError_NormalizesScopedDetails(t *testing.T) {
	rich := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: strings.Repeat("A-_.9", 12) + "abcd",
		Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeSharedPool, ModelScope: "claude-opus", Origin: aipapi.LimitOriginTenantTier,
		CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: "America/New_York",
		ThresholdPresent: true, Threshold: math.MaxInt64,
		ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementEstimated,
		RetryAfterSeconds: 86400, RetryEstimated: true, Advice: aipapi.LimitAdviceBudgetExhausted,
	}
	coarse := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Metric: rich.Metric, Unit: rich.Unit, Scope: rich.Scope,
		RetryAfterSeconds: rich.RetryAfterSeconds, RetryEstimated: true, Advice: rich.Advice,
	}
	for _, tc := range []struct {
		name string
		set  func(*aipapi.LimitDenialDetails)
		want aipapi.LimitDenialDetails
	}{
		{"scoped with present zero", func(*aipapi.LimitDenialDetails) {}, rich},
		{"coarse", func(d *aipapi.LimitDenialDetails) { d.Disclosure = "" }, coarse},
		{"invalid model scope", func(d *aipapi.LimitDenialDetails) { d.ModelScope = "claude opus/../x" }, func() aipapi.LimitDenialDetails {
			d := rich
			d.ModelScope = ""
			return d
		}()},
		{"overlong model scope", func(d *aipapi.LimitDenialDetails) { d.ModelScope = strings.Repeat("m", 65) }, func() aipapi.LimitDenialDetails {
			d := rich
			d.ModelScope = ""
			return d
		}()},
		{"unknown authorization", func(d *aipapi.LimitDenialDetails) { d.Disclosure = "unknown" }, coarse},
		{"overload", func(d *aipapi.LimitDenialDetails) {
			d.Class, d.Reason = aipapi.LimitClassOverload, aipapi.LimitReasonHostPressure
			d.Metric, d.Unit, d.Scope = aipapi.LimitMetricHostPressure, aipapi.LimitUnitHostPressure, aipapi.LimitScopeHost
		}, aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure, Metric: aipapi.LimitMetricHostPressure, Unit: aipapi.LimitUnitHostPressure, Scope: aipapi.LimitScopeHost, RetryAfterSeconds: 86400, RetryEstimated: true}},
		{"unknown reason", func(d *aipapi.LimitDenialDetails) { d.Reason = "private-reason" }, func() aipapi.LimitDenialDetails {
			d := coarse
			d.Reason, d.Advice = aipapi.LimitReasonGeneric, ""
			return d
		}()},
		{"wrong class reason", func(d *aipapi.LimitDenialDetails) { d.Reason = aipapi.LimitReasonHostCapacity }, func() aipapi.LimitDenialDetails {
			d := coarse
			d.Reason, d.Advice = aipapi.LimitReasonGeneric, ""
			return d
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rich
			tc.set(&in)
			refusal, err := aipapi.NewLimitDenialError(in)
			require.NoError(t, err)
			require.Equal(t, tc.want, refusal.Details())
			encoded, err := json.Marshal(refusal.Details())
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), 2048)
		})
	}
}

func TestLimitDenialError_CostDiagnosticNormalization(t *testing.T) {
	d := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, Metric: aipapi.LimitMetricBilledCost, Unit: aipapi.LimitUnitMoneyNano,
		Scope: aipapi.LimitScopeUser, Currency: "USD", CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: "UTC",
		Threshold: 10, ThresholdPresent: true, Observed: 10, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact,
		Advice: aipapi.LimitAdviceBudgetExhausted, RetryAfterSeconds: 10,
	}
	for _, tc := range []struct {
		name                string
		change              func(*aipapi.LimitDenialDetails)
		currency            string
		threshold, observed bool
	}{
		{"individual", func(*aipapi.LimitDenialDetails) {}, "USD", true, true},
		{"coarse", func(d *aipapi.LimitDenialDetails) { d.Disclosure = "" }, "", false, false},
		{"bad currency", func(d *aipapi.LimitDenialDetails) { d.Currency = "USD\nsecret" }, "", false, false},
		{"large currency", func(d *aipapi.LimitDenialDetails) { d.Currency = strings.Repeat("X", 17) }, "", false, false},
		{"other metric", func(d *aipapi.LimitDenialDetails) { d.Metric = aipapi.LimitMetricTokens; d.RetryAfterSeconds = 0 }, "", false, false},
		{"unit alone", func(d *aipapi.LimitDenialDetails) { d.Metric = ""; d.RetryAfterSeconds = 0 }, "", false, false},
		{"pool", func(d *aipapi.LimitDenialDetails) { d.Scope = aipapi.LimitScopeSharedPool }, "USD", false, false},
		{"rolling", func(d *aipapi.LimitDenialDetails) { d.CalendarPeriod = ""; d.Timezone = ""; d.RollingSeconds = 3600 }, "USD", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := d
			tc.change(&in)
			err, createErr := aipapi.NewLimitDenialError(in)
			require.NoError(t, createErr)
			snapshot := err.Details()
			require.Equal(t, tc.currency, snapshot.Currency)
			require.Equal(t, tc.threshold, snapshot.ThresholdPresent)
			require.Equal(t, tc.observed, snapshot.ObservedPresent)
			require.Zero(t, snapshot.RetryAfterSeconds)
		})
	}
}

func TestLimitDenialError_OmitsUnverifiedFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in, want aipapi.LimitDenialDetails
	}{
		{"bounded rolling", aipapi.LimitDenialDetails{RollingSeconds: 31622400}, aipapi.LimitDenialDetails{RollingSeconds: 31622400}},
		{"overlong rolling", aipapi.LimitDenialDetails{RollingSeconds: 31622401}, aipapi.LimitDenialDetails{}},
		{"negative rolling", aipapi.LimitDenialDetails{RollingSeconds: -1}, aipapi.LimitDenialDetails{}},
		{"contradictory windows", aipapi.LimitDenialDetails{RollingSeconds: 1, CalendarPeriod: aipapi.LimitCalendarDay, Timezone: "UTC"}, aipapi.LimitDenialDetails{}},
		{"unknown period", aipapi.LimitDenialDetails{CalendarPeriod: "century", Timezone: "UTC"}, aipapi.LimitDenialDetails{}},
		{"missing timezone", aipapi.LimitDenialDetails{CalendarPeriod: aipapi.LimitCalendarYear}, aipapi.LimitDenialDetails{}},
		{"malformed timezone", aipapi.LimitDenialDetails{CalendarPeriod: aipapi.LimitCalendarWeek, Timezone: "../secret"}, aipapi.LimitDenialDetails{}},
		{"overlong timezone", aipapi.LimitDenialDetails{CalendarPeriod: aipapi.LimitCalendarMonth, Timezone: strings.Repeat("s", 65)}, aipapi.LimitDenialDetails{}},
		{"invalid ID", aipapi.LimitDenialDetails{PublicLimitID: "private/id\n\xff"}, aipapi.LimitDenialDetails{}},
		{"overlong ID", aipapi.LimitDenialDetails{PublicLimitID: strings.Repeat("x", 1<<20)}, aipapi.LimitDenialDetails{}},
		{"unknown enums", aipapi.LimitDenialDetails{Metric: "secret-metric", Unit: "secret-unit", Scope: "secret-scope", Origin: "secret-origin", Advice: "secret-advice"}, aipapi.LimitDenialDetails{}},
		{"missing unit", aipapi.LimitDenialDetails{Threshold: 7, ThresholdPresent: true, Observed: 9, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact}, aipapi.LimitDenialDetails{}},
		{"incompatible unit", aipapi.LimitDenialDetails{Metric: aipapi.LimitMetricRequests, Unit: aipapi.LimitUnitInputTokens, Threshold: 7, ThresholdPresent: true}, aipapi.LimitDenialDetails{Metric: aipapi.LimitMetricRequests}},
		{"negative quantities", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, Threshold: -1, ThresholdPresent: true, Observed: -1, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests}},
		{"quantity presence and quality", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, Threshold: 7, Observed: 9, ObservedPresent: true, MeasurementQuality: "unknown"}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests}},
		{"present exact zero", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, ThresholdPresent: true, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, ThresholdPresent: true, ObservedPresent: true, MeasurementQuality: aipapi.LimitMeasurementExact}},
		{"no bounded recovery", aipapi.LimitDenialDetails{RetryEstimated: true, Advice: aipapi.LimitAdviceBudgetExhausted}, aipapi.LimitDenialDetails{Advice: aipapi.LimitAdviceBudgetExhausted}},
		{"too long recovery", aipapi.LimitDenialDetails{RetryAfterSeconds: 86401, RetryEstimated: true}, aipapi.LimitDenialDetails{}},
		{"negative recovery", aipapi.LimitDenialDetails{RetryAfterSeconds: -1, RetryEstimated: true}, aipapi.LimitDenialDetails{}},
		{"concurrency has no window", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonConcurrency, RollingSeconds: 60, RetryAfterSeconds: 1}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonConcurrency, RetryAfterSeconds: 1}},
		{"unit-only active requests has no rolling window", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitActiveRequests, RollingSeconds: 60}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitActiveRequests}},
		{"unit-only connections has no calendar window", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitConnections, CalendarPeriod: aipapi.LimitCalendarDay, Timezone: "UTC"}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitConnections}},
		{"unit-only request count supports windows", aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, RollingSeconds: 60}, aipapi.LimitDenialDetails{Unit: aipapi.LimitUnitRequests, RollingSeconds: 60}},
		{"attribution dimension on generic reason is dropped", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonGeneric, AttributionDimension: aipapi.LimitAttributionProject}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonGeneric}},
		{"unknown attribution dimension is dropped", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired, AttributionDimension: "tenant-secret"}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired}},
		{"do-not-retry advice on quota is dropped", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonQuota, Advice: aipapi.LimitAdviceDoNotRetry, AttributionDimension: aipapi.LimitAttributionProject}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonQuota}},
		{"budget-exhausted advice on attribution is dropped", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired, Advice: aipapi.LimitAdviceBudgetExhausted, AttributionDimension: aipapi.LimitAttributionProject}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired, AttributionDimension: aipapi.LimitAttributionProject}},
		{"do-not-retry clears retry-after", aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired, Advice: aipapi.LimitAdviceDoNotRetry, AttributionDimension: aipapi.LimitAttributionProject, RetryAfterSeconds: 60, RetryEstimated: true}, aipapi.LimitDenialDetails{Reason: aipapi.LimitReasonAttributionRequired, Advice: aipapi.LimitAdviceDoNotRetry, AttributionDimension: aipapi.LimitAttributionProject}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Class, tc.want.Class = aipapi.LimitClassCaller, aipapi.LimitClassCaller
			tc.in.Disclosure, tc.want.Disclosure = aipapi.LimitDisclosureScoped, aipapi.LimitDisclosureScoped
			if tc.in.Reason == "" {
				tc.in.Reason, tc.want.Reason = aipapi.LimitReasonQuota, aipapi.LimitReasonQuota
			}
			refusal, err := aipapi.NewLimitDenialError(tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, refusal.Details())
		})
	}
}

// Missing trusted attribution is a distinct caller refusal: the caller must
// attach a dimension and resubmit corrected, so the typed signal carries
// the finite dimension category and do-not-retry advice, never a scope value.
func TestLimitDenialError_AttributionContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		dim  aipapi.LimitAttributionDimension
		want string
	}{
		{"project", aipapi.LimitAttributionProject, "project"},
		{"department", aipapi.LimitAttributionDepartment, "department"},
		{"cost center", aipapi.LimitAttributionCostCenter, "cost_center"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
				Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
				Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_" + tc.want,
				Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier,
				AttributionDimension: tc.dim, Advice: aipapi.LimitAdviceDoNotRetry,
			})
			require.NoError(t, err)
			d := refusal.Details()
			require.Equal(t, tc.dim, d.AttributionDimension)
			require.Equal(t, aipapi.LimitAdviceDoNotRetry, d.Advice)
			require.Equal(t, "trusted attribution required", refusal.Error())
			encoded, err := json.Marshal(d)
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"AttributionDimension":"`+tc.want+`"`)
		})
	}

	// Coarse pre-authentication denials keep only the safe categories: the
	// dimension and advice survive, scoped identifiers and quantities do not.
	coarse, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
		PublicLimitID: "unattributed_project", Scope: aipapi.LimitScopeUser, Origin: aipapi.LimitOriginTenantTier,
		AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry,
		Threshold: 7, ThresholdPresent: true, Unit: aipapi.LimitUnitRequests,
	})
	require.NoError(t, err)
	d := coarse.Details()
	require.Equal(t, aipapi.LimitAttributionProject, d.AttributionDimension)
	require.Equal(t, aipapi.LimitAdviceDoNotRetry, d.Advice)
	require.Empty(t, d.PublicLimitID)
	require.Empty(t, d.Origin)
	require.False(t, d.ThresholdPresent)

	// Attribution-required is caller-only: overload downgrades to generic
	// coarse and drops dimension and advice.
	overload, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonAttributionRequired,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project",
		AttributionDimension: aipapi.LimitAttributionProject, Advice: aipapi.LimitAdviceDoNotRetry,
		RetryAfterSeconds: 5,
	})
	require.NoError(t, err)
	require.Equal(t, aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonGeneric, RetryAfterSeconds: 5,
	}, overload.Details())

	// The zero dimension stays absent in JSON, not an empty string.
	absent, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(absent.Details())
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"AttributionDimension"`)
}
