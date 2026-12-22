package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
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
