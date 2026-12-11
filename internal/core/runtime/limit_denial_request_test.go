package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/stretchr/testify/require"
)

func limitTestCall(mode aipapi.DeliveryMode) *aipapi.Call {
	return &aipapi.Call{
		ID: "request-limit", Route: aipapi.RouteIntent{Selector: "backend-1:model-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: mode},
		Items:      []aipapi.Item{textMessageItem(aipapi.RoleUser, "hi")},
	}
}

func requireLimitDenial(t *testing.T, err error, want aipapi.LimitDenialDetails) {
	t.Helper()
	var denial *aipapi.LimitDenialError
	require.ErrorAs(t, err, &denial)
	require.Equal(t, want, denial.Details())
	require.ErrorIs(t, err, aipapi.ErrPolicyDenied)
}

func TestExecute_RequestUsageLimitDenial(t *testing.T) {
	rich := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "monthly-requests", Scope: aipapi.LimitScopeUser,
		Unit: aipapi.LimitUnitRequests, ThresholdPresent: true, Threshold: 100, ObservedPresent: true, Observed: 100,
		MeasurementQuality: aipapi.LimitMeasurementExact, Advice: aipapi.LimitAdviceBudgetExhausted,
	}
	host := aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostCapacity, Scope: aipapi.LimitScopeHost}
	for _, tc := range []struct {
		name    string
		reason  string
		details *aipapi.LimitDenialDetails
		outcome usagelimit.DecisionOutcome
		want    aipapi.LimitDenialDetails
	}{
		{name: "rate", reason: "rate_limited", outcome: usagelimit.DecisionOutcomeDeny, want: aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate}},
		{name: "quota", reason: "quota_exceeded", outcome: usagelimit.DecisionOutcomeDeny, want: aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}},
		{name: "selected detail", details: &rich, outcome: usagelimit.DecisionOutcomeDeny, want: rich},
		{name: "explicit overload", details: &host, outcome: usagelimit.DecisionOutcomeDeny, want: host},
		{name: "invalid detail keeps known refusal", reason: "quota_exceeded", details: &aipapi.LimitDenialDetails{Class: "invalid"}, outcome: usagelimit.DecisionOutcomeDeny, want: aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}},
		{name: "unavailable snapshot", reason: "unavailable", outcome: usagelimit.DecisionOutcomeDeny, details: &rich},
		{name: "reservation conflict decision", reason: "reservation_failed", outcome: usagelimit.DecisionOutcomeDeny, details: &rich},
		{name: "unknown denial", outcome: usagelimit.DecisionOutcomeDeny},
		{name: "error outcome with stale detail", reason: "quota_exceeded", outcome: usagelimit.DecisionOutcomeError, details: &rich},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &recordingAuthorityService{admitResult: usagelimit.AdmissionResult{
				Outcome: tc.outcome, SelectedRuleID: "private-rule-1", RuleIDs: []string{"private-rule-1", "private-rule-2"},
				PolicyRecord: policydecision.Record{ReasonCode: tc.reason, ClientMessage: "secret-message", Annotations: map[string]string{"x": "private-tenant"}},
				LimitDenial:  tc.details,
			}}
			conc := &recordingConcurrency{expiresIn: time.Minute}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			ex.RequestCoordinator, ex.AttemptCoordinator = BuildAuthorityCoordinators(svc, conc)
			stream, err := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeStreaming))
			require.Nil(t, stream)
			require.Error(t, err)
			if tc.want.Class != "" {
				requireLimitDenial(t, err, tc.want)
				require.NotContains(t, err.Error(), "private-rule")
				require.NotContains(t, err.Error(), "secret-message")
			} else {
				_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
				require.False(t, isLimit)
				var denied *authoritycoord.DeniedError
				require.ErrorAs(t, err, &denied)
			}
			require.Zero(t, backend.openCalls.Load())
			require.EqualValues(t, 1, svc.admitCalls.Load())
			in := svc.lastAdmit()
			require.Equal(t, metering.LifecycleLogicalRequest, in.LifecycleScope)
			require.Equal(t, "request-limit", in.ReservationKey.LogicalRequestID)
			require.NotEmpty(t, in.ReservationKey.ALegID)
			require.Empty(t, in.ReservationKey.BLegID)
			require.EqualValues(t, 1, in.RequestCount.Value)
			require.Zero(t, svc.releaseCalls.Load())
			require.Zero(t, svc.settleCalls.Load())
			require.EqualValues(t, 1, conc.admitCount.Load())
			require.EqualValues(t, 1, conc.released.Load())
		})
	}
}

type limitRequestProvider struct {
	settleRecordingRequestProvider
	decision        authority.Decision
	err             error
	admissions      int
	releasedHandles []string
}

func (p *limitRequestProvider) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	p.admissions++
	return p.decision, p.err
}

func (p *limitRequestProvider) ReleaseRequest(ctx context.Context, in authority.RequestRelease) error {
	p.releasedHandles = append(p.releasedHandles, in.Handles...)
	return p.settleRecordingRequestProvider.ReleaseRequest(ctx, in)
}

func TestExecute_RequestLimitSelectionAndCompensation(t *testing.T) {
	selected := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "selected"}
	other := aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure}
	providerRefusal, err := aipapi.NewLimitDenialError(other)
	require.NoError(t, err)
	financial := &billing.FinancialDenial{Code: billing.FinancialSpendLimitExceeded}
	for _, tc := range []struct {
		name            string
		decision        authority.Decision
		err             error
		wantLimit       bool
		wantUnavailable bool
		wantHold        bool
		wantAllow       bool
	}{
		{name: "selected required", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, wantLimit: true},
		{name: "generic selected, not advisory", decision: authority.Decision{Kind: authority.DecisionDeny}},
		{name: "malformed with hold", decision: authority.Decision{Kind: authority.DecisionDeny, Reservations: []authority.Reservation{{Handle: "current-h"}}, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, wantHold: true},
		{name: "unavailable wrapped limit", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, err: providerRefusal, wantUnavailable: true},
		{name: "canceled", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, err: context.Canceled, wantUnavailable: true},
		{name: "financial failure", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, err: errors.Join(financial, providerRefusal), wantUnavailable: true},
		{name: "allow despite advisory and fail-open", decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &selected}}, err: providerRefusal, wantAllow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := &limitRequestProvider{decision: authority.Decision{Kind: authority.DecisionAllow, Reservations: []authority.Reservation{{Handle: "prior-h", Quantity: &metering.Quantity{Present: true, Value: 1}}}, Evidence: authority.SafeEvidence{LimitDenial: &other}}}
			advisory := &limitRequestProvider{decision: authority.Decision{Kind: authority.DecisionDeny, Evidence: authority.SafeEvidence{LimitDenial: &other}}}
			provider := &limitRequestProvider{decision: tc.decision, err: tc.err}
			sibling := &limitRequestProvider{decision: authority.Decision{Kind: authority.DecisionAllow}}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, nil)
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{
				{ID: "c-selected", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provider},
				{ID: "a-prior", Class: authoritycoord.PriorityCreditWallet, Provider: prior},
				{ID: "b-advisory", Class: authoritycoord.PriorityCreditWallet, Provider: advisory, Strength: authority.StrengthAdvisory},
				{ID: "d-sibling", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: sibling},
			}}
			if tc.wantAllow {
				ex.RequestCoordinator.Slots[0].FailureBehavior = authority.FailureFailOpen
				backend.openFn = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
				}
			}
			stream, err := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeStreaming))
			require.EqualValues(t, 1, provider.admissions, "Execute error: %v", err)
			require.EqualValues(t, 1, advisory.admissions)
			require.Zero(t, advisory.releaseCalls.Load())
			require.Equal(t, []string{"prior-h"}, prior.releasedHandles)
			if tc.wantAllow {
				require.NoError(t, err)
				require.NotNil(t, stream)
				_, err = aipapi.Collect(t.Context(), stream)
				require.NoError(t, err)
				require.EqualValues(t, 1, backend.openCalls.Load())
				require.Equal(t, 1, sibling.admissions)
				return
			}
			require.Nil(t, stream)
			require.Error(t, err)
			require.Zero(t, backend.openCalls.Load())
			require.Zero(t, sibling.admissions)
			if tc.wantLimit {
				requireLimitDenial(t, err, selected)
			} else if tc.wantUnavailable {
				var unavailable *authoritycoord.UnavailableError
				require.ErrorAs(t, err, &unavailable)
				require.ErrorIs(t, err, tc.err)
			} else {
				_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
				require.False(t, isLimit)
				var denied *authoritycoord.DeniedError
				require.ErrorAs(t, err, &denied)
			}
			require.EqualValues(t, 1, prior.releaseCalls.Load())
			if tc.wantHold {
				require.Equal(t, []string{"current-h"}, provider.releasedHandles)
				require.EqualValues(t, 1, provider.releaseCalls.Load())
			} else {
				require.Empty(t, provider.releasedHandles)
			}
		})
	}
}
