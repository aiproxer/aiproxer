package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	compatibleadmission "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/compatible"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/stretchr/testify/require"
)

func TestExecute_AttemptUsageLimitDenial(t *testing.T) {
	coarse := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate}
	rich := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: "daily-tokens", Unit: aipapi.LimitUnitTotalTokens, ThresholdPresent: true, Threshold: 200, ObservedPresent: true,
		Observed: 200, MeasurementQuality: aipapi.LimitMeasurementExact, RollingSeconds: 86400,
	}
	for _, tc := range []struct {
		name        string
		coordinated bool
		precheck    bool
		mode        aipapi.DeliveryMode
		result      usagelimit.AdmissionResult
		want        aipapi.LimitDenialDetails
	}{
		{name: "estimate", precheck: true, mode: aipapi.DeliveryModeStreaming, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, PolicyRecord: policydecision.Record{ReasonCode: "rate_limited"}}, want: coarse},
		{name: "direct authoritative", mode: aipapi.DeliveryModeNonStreaming, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &rich}, want: rich},
		{name: "coordinated legacy", coordinated: true, mode: aipapi.DeliveryModeStreaming, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, PolicyRecord: policydecision.Record{ReasonCode: "rate_limited"}}, want: coarse},
		{name: "coordinated rich", coordinated: true, mode: aipapi.DeliveryModeNonStreaming, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &rich}, want: rich},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &recordingAuthorityService{admitFn: func(in usagelimit.AdmissionInput) (usagelimit.AdmissionResult, error) {
				if !in.EstimateOnly || tc.precheck {
					return tc.result, nil
				}
				if tc.coordinated && in.SkipEvidence {
					// Side-effect-free coordinator preview ignores a denial without error;
					// only the authoritative decision determines the refusal.
					return usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &coarse}, nil
				}
				return usagelimit.AdmissionResult{Allowed: true, Outcome: usagelimit.DecisionOutcomeAllow}, nil
			}}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			be := ex.Backends["backend-1"]
			be.TransportCaps = aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
				Operation: aipapi.OperationOpenAIChatCompletions,
				Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming},
			})
			ex.Backends["backend-1"] = be
			prior := &recordingAttemptProvider{id: "prior"}
			if tc.coordinated {
				_, ex.AttemptCoordinator = BuildAuthorityCoordinators(svc, nil)
				ex.AttemptCoordinator.Slots = append(ex.AttemptCoordinator.Slots, authoritycoord.AttemptSlot{ID: "prior", Class: authoritycoord.AttemptPriorityHardSpend, Provider: prior})
			}
			stream, err := ex.Execute(t.Context(), limitTestCall(tc.mode))
			require.Nil(t, stream)
			requireLimitDenial(t, err, tc.want)
			require.True(t, isParallelFatalErr(err))
			require.False(t, isAttemptFailureForEvidence(recordAttemptParams{Outcome: aipapi.AttemptSurfacedFailure, DetailErr: err}))
			require.Zero(t, backend.openCalls.Load())
			require.Zero(t, svc.releaseCalls.Load())
			require.Zero(t, svc.settleCalls.Load())
			calls := svc.admitInputs()
			if tc.precheck {
				require.Len(t, calls, 1)
				require.True(t, calls[0].EstimateOnly)
				require.Empty(t, calls[0].Correlation.BLegID)
			} else {
				require.Len(t, calls, 3)
				require.True(t, calls[0].EstimateOnly)
				require.True(t, calls[1].EstimateOnly && calls[1].SkipEvidence)
				in := calls[2]
				require.False(t, in.EstimateOnly || in.SkipEvidence)
				require.Equal(t, metering.LifecycleBackendAttempt, in.LifecycleScope)
				if tc.coordinated {
					require.Equal(t, metering.PerspectiveOperator, in.Perspective)
				} else {
					require.Empty(t, in.Perspective, "legacy direct admission preserves its unset perspective")
				}
				require.Equal(t, "request-limit", in.ReservationKey.LogicalRequestID)
				require.NotEmpty(t, in.Correlation.ALegID)
				require.NotEmpty(t, in.Correlation.BLegID)
				require.Equal(t, in.Correlation.BLegID, in.ReservationKey.BLegID)
				require.EqualValues(t, 1, in.Correlation.AttemptSeq)
			}
			if tc.coordinated {
				require.EqualValues(t, 1, prior.admitCalls.Load())
				require.EqualValues(t, 1, prior.releaseCalls.Load())
				require.Zero(t, prior.settleCalls.Load())
			}
		})
	}
}

func TestExecute_AttemptUsageRefusalIsNotCapacityOnFailure(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}
	limit, err := aipapi.NewLimitDenialError(details)
	require.NoError(t, err)
	finance := &billing.FinancialDenial{Code: billing.FinancialInsufficientFunds}
	for _, tc := range []struct {
		name            string
		coordinated     bool
		previewFailure  bool
		result          usagelimit.AdmissionResult
		err             error
		wantFailure     bool
		wantUnavailable bool
		wantRelease     bool
	}{
		{name: "raw conflict", result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: usagelimit.ErrReservationConflict},
		{name: "failed snapshot", result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, PolicyRecord: policydecision.Record{ReasonCode: "unavailable"}, LimitDenial: &details}},
		{name: "malformed deny with hold", result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, Reserved: true, ReservationID: "claimed", ReservedAmount: authorityInputAmount(1), LimitDenial: &details}, wantRelease: true},
		{name: "direct unavailable wrapped limit", result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: limit, wantFailure: true},
		{name: "coordinator unavailable wrapped limit", coordinated: true, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: limit, wantFailure: true, wantUnavailable: true},
		{name: "coordinator unavailable wraps deny", coordinated: true, err: &authoritycoord.DeniedError{ProviderID: "quota", Decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &details}}}, wantFailure: true, wantUnavailable: true},
		{name: "preview direct error", previewFailure: true, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: limit, wantUnavailable: true},
		{name: "preview coordinator error", coordinated: true, previewFailure: true, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: limit, wantUnavailable: true},
		{name: "financial", coordinated: true, result: usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, err: errors.Join(finance, limit), wantFailure: true, wantUnavailable: true},
		{name: "cancel", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &recordingAuthorityService{admitFn: func(in usagelimit.AdmissionInput) (usagelimit.AdmissionResult, error) {
				if !in.EstimateOnly || (tc.previewFailure && in.SkipEvidence) {
					return tc.result, tc.err
				}
				return usagelimit.AdmissionResult{Allowed: true, Outcome: usagelimit.DecisionOutcomeAllow}, nil
			}}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			if tc.coordinated {
				_, ex.AttemptCoordinator = BuildAuthorityCoordinators(svc, nil)
			}
			stream, err := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeStreaming))
			require.Nil(t, stream)
			require.Error(t, err)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			}
			if tc.wantUnavailable {
				var unavailable *authoritycoord.UnavailableError
				require.ErrorAs(t, err, &unavailable)
			}
			if tc.wantFailure {
				require.True(t, aipapi.IsPolicyFailure(err))
			}
			if _, containsLimit := errors.AsType[*aipapi.LimitDenialError](tc.err); !containsLimit {
				_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
				require.False(t, isLimit)
			}
			wantFatal := tc.err == nil || errors.Is(tc.err, usagelimit.ErrReservationConflict)
			if wantFatal {
				require.ErrorIs(t, err, aipapi.ErrPolicyDenied)
			}
			if errors.Is(tc.err, billing.ErrInsufficientFunds) {
				require.ErrorIs(t, err, billing.ErrInsufficientFunds)
				require.ErrorAs(t, err, new(*billing.FinancialDenial))
			}
			require.Equal(t, wantFatal, isParallelFatalErr(err), "error: %v", err)
			require.Zero(t, backend.openCalls.Load())
			require.Zero(t, svc.settleCalls.Load())
			if tc.wantRelease {
				require.EqualValues(t, 1, svc.releaseCalls.Load())
				require.Equal(t, "claimed", svc.lastRelease().ReservationID)
			} else {
				require.Zero(t, svc.releaseCalls.Load())
			}
			if tc.previewFailure {
				require.EqualValues(t, 2, svc.admitCalls.Load())
			} else {
				require.EqualValues(t, 3, svc.admitCalls.Load())
			}
		})
	}
}

func TestParallelFatalErr_IndependentFatalIdentitySurvivesUnavailable(t *testing.T) {
	limit, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller})
	require.NoError(t, err)
	unavailable := mapAttemptAuthorityCoordinatorError(&authoritycoord.UnavailableError{ProviderID: "quota", Err: limit})
	require.False(t, isParallelFatalErr(fmt.Errorf("attempt: %w", unavailable)))
	malformed := aipapi.NewPolicyMalformedError("attempt", "", "", "", "", limit)
	require.False(t, isParallelFatalErr(fmt.Errorf("attempt: %w", malformed)))
	require.True(t, isParallelFatalErr(errors.Join(malformed, limit)))
	for _, fatal := range []error{limit, aipapi.ErrPolicyDenied, aipapi.ErrMaxRouteAttempts, aipapi.ErrTTFTTimeout} {
		require.True(t, isParallelFatalErr(errors.Join(unavailable, fatal)), "lost independent fatal error %v", fatal)
	}
}

func TestExecute_ParallelUnavailableLimitAllowsExistingFallback(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}
	limit, err := aipapi.NewLimitDenialError(details)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "unavailable", err: limit},
		{name: "genuine denial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &recordingAuthorityService{admitFn: func(in usagelimit.AdmissionInput) (usagelimit.AdmissionResult, error) {
				if in.EstimateOnly || in.Correlation.BackendID == "fallback" {
					return usagelimit.AdmissionResult{Allowed: true, Outcome: usagelimit.DecisionOutcomeAllow}, nil
				}
				return usagelimit.AdmissionResult{Outcome: usagelimit.DecisionOutcomeDeny, LimitDenial: &details}, tc.err
			}}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			_, ex.AttemptCoordinator = BuildAuthorityCoordinators(svc, nil)
			ex.Backends["backend-2"] = ex.Backends["backend-1"]
			ex.Backends["fallback"] = ex.Backends["backend-1"]
			backend.openFn = func(_ context.Context, _ aipapi.Call, c routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: c.Primary.Backend},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			}
			call := limitTestCall(aipapi.DeliveryModeStreaming)
			call.Route.Selector = "backend-1:model-1!backend-2:model-1|fallback:model-1"
			stream, err := ex.Execute(t.Context(), call)
			if tc.err == nil {
				require.Nil(t, stream)
				requireLimitDenial(t, err, details)
				require.Zero(t, backend.openCalls.Load())
				return
			}
			require.NoError(t, err)
			collected, err := aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			require.Equal(t, "fallback", collected.Text.String())
			require.EqualValues(t, 1, backend.openCalls.Load())
		})
	}
}

type limitAttemptProvider struct {
	recordingAttemptProvider
	decision        authority.Decision
	releasedHandles []string
}

func (p *limitAttemptProvider) AdmitAttempt(context.Context, authority.AttemptAdmission) (authority.Decision, error) {
	p.admitCalls.Add(1)
	return p.decision, nil
}

func (p *limitAttemptProvider) ReleaseAttempt(ctx context.Context, in authority.AttemptRelease) error {
	p.releasedHandles = append(p.releasedHandles, in.Handles...)
	return p.recordingAttemptProvider.ReleaseAttempt(ctx, in)
}

func TestExecute_AttemptLimitRequiresValidSelectedDenial(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency}
	for _, tc := range []struct {
		name, id string
		decision authority.Decision
		want     aipapi.LimitDenialDetails
	}{
		{name: "typed", id: "quota", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &details}}, want: details},
		{name: "exact legacy evidence pair", id: "quota", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{Category: "concurrency_limit", Code: "capacity_exceeded"}}, want: aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency, Metric: aipapi.LimitMetricActiveRequests, Unit: aipapi.LimitUnitActiveRequests}},
		{name: "malformed compatible", id: compatibleadmission.ProviderID, decision: authority.Decision{Kind: authority.DecisionDeny, Reservations: []authority.Reservation{{Handle: "current-h"}}, Evidence: authority.SafeEvidence{Category: "concurrency_limit", Code: "capacity_exceeded", LimitDenial: &details}}},
		{name: "arbitrary category", id: "quota", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{Category: "concurrency_limit", Code: "unavailable"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := &recordingAttemptProvider{id: "prior"}
			provider := &limitAttemptProvider{decision: tc.decision}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, nil)
			ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{
				{ID: "prior", Class: authoritycoord.AttemptPriorityHardSpend, Provider: prior},
				{ID: tc.id, Class: authoritycoord.AttemptPriorityQuotaRate, Provider: provider},
			}}
			stream, err := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeStreaming))
			require.Nil(t, stream)
			require.ErrorIs(t, err, aipapi.ErrPolicyDenied)
			if tc.want.Class != "" {
				requireLimitDenial(t, err, tc.want)
			} else {
				_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
				require.False(t, isLimit)
			}
			require.Zero(t, backend.openCalls.Load())
			require.EqualValues(t, 1, prior.releaseCalls.Load())
			require.EqualValues(t, 1, provider.admitCalls.Load())
			if len(tc.decision.Reservations) > 0 {
				require.Equal(t, []string{"current-h"}, provider.releasedHandles)
				require.EqualValues(t, 1, provider.releaseCalls.Load())
			} else {
				require.Zero(t, provider.releaseCalls.Load())
			}
		})
	}
}
