package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	compatibleadmission "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/compatible"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/stretchr/testify/require"
)

func TestExecute_AttemptProviderFailureClassification(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}
	limit, err := aipapi.NewLimitDenialError(details)
	require.NoError(t, err)
	finance := &billing.FinancialDenial{Code: billing.FinancialInsufficientFunds}
	for _, tc := range []struct {
		name        string
		err         error
		wantFailure bool
		wantFatal   bool
	}{
		{name: "unavailable wraps limit", err: limit, wantFailure: true},
		{name: "financial failure", err: errors.Join(finance, limit), wantFailure: true},
		{name: "cancel", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &recordingAuthorityService{admitErr: tc.err}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			stream, execErr := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeStreaming))
			require.Nil(t, stream)
			require.Error(t, execErr)
			require.ErrorIs(t, execErr, tc.err)
			if tc.wantFailure {
				require.True(t, aipapi.IsPolicyFailure(execErr))
				var unavailable *authoritycoord.UnavailableError
				require.ErrorAs(t, execErr, &unavailable)
			}
			if errors.Is(tc.err, billing.ErrInsufficientFunds) {
				require.ErrorIs(t, execErr, billing.ErrInsufficientFunds)
				require.ErrorAs(t, execErr, new(*billing.FinancialDenial))
			}
			if errors.Is(tc.err, context.Canceled) {
				require.False(t, aipapi.IsPolicyFailure(execErr))
			}
			require.Equal(t, tc.wantFatal, isParallelFatalErr(execErr), "error: %v", execErr)
			require.Zero(t, backend.openCalls.Load())
			require.Zero(t, svc.settleCalls.Load())
			require.Zero(t, svc.releaseCalls.Load())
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
			svc := &recordingAuthorityService{admitFn: func(in authority.AttemptAdmission) (authority.Decision, error) {
				if in.BackendID == "fallback" {
					return testAllowDecision(), nil
				}
				return testDenyDecision(&details), tc.err
			}}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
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
			stream, execErr := ex.Execute(t.Context(), call)
			if tc.err == nil {
				require.Nil(t, stream)
				requireLimitDenial(t, execErr, details)
				require.Zero(t, backend.openCalls.Load())
				return
			}
			require.NoError(t, execErr)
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
