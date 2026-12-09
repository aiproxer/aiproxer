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

func TestLimitDenialError_NormalizesScopedDetails(t *testing.T) {
	rich := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: strings.Repeat("A-_.9", 12) + "abcd",
		Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginTenantTier,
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
