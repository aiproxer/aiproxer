package authoritycoord_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

func TestRequestCoordinator_DenialEvidenceSnapshot(t *testing.T) {
	selected := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, PublicLimitID: "selected"}
	other := aipapi.LimitDenialDetails{Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure}
	provider := func(kind authority.DecisionKind, details *aipapi.LimitDenialDetails) *fakeRequestProvider {
		return &fakeRequestProvider{admit: func(context.Context, authority.RequestAdmission) (authority.Decision, error) {
			return authority.Decision{Kind: kind, Evidence: authority.SafeEvidence{LimitDenial: details}}, nil
		}}
	}
	lease := &fakeConcurrencyProvider{}
	coord := &authoritycoord.RequestCoordinator{
		Concurrency: &trackingConcurrency{fake: lease, onRelease: func(string) {
			selected.PublicLimitID = "changed-during-compensation"
		}},
		Slots: []authoritycoord.RequestSlot{
			{ID: "c-required-denial", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provider(authority.DecisionDeny, &selected)},
			{ID: "b-advisory", Class: authoritycoord.PriorityCreditWallet, Strength: authority.StrengthAdvisory, Provider: provider(authority.DecisionDeny, &other)},
			{ID: "a-allow", Class: authoritycoord.PriorityCreditWallet, Provider: provider(authority.DecisionAllow, &other)},
		},
	}
	d, err := coord.Admit(t.Context(), validRequestAdmission())
	require.EqualValues(t, 1, lease.released.Load())
	require.Equal(t, "changed-during-compensation", selected.PublicLimitID)
	selected.PublicLimitID = "changed-after-admit"
	var denied *authoritycoord.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "c-required-denial", denied.ProviderID)
	require.NotNil(t, denied.Decision.Evidence.LimitDenial)
	require.Equal(t, "selected", denied.Decision.Evidence.LimitDenial.PublicLimitID)
	require.Len(t, d.ProviderDecisions, 3)
	require.Nil(t, d.ProviderDecisions[0].Evidence.LimitDenial)
	require.Nil(t, d.ProviderDecisions[1].Evidence.LimitDenial)
	require.Equal(t, denied.Decision.Evidence.LimitDenial, d.ProviderDecisions[2].Evidence.LimitDenial)
	require.Nil(t, d.Evidence.LimitDenial)
}

func TestRequestCoordinator_ErrorOnlyDenialEvidenceDoesNotRecordDecision(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}
	providerErr := errors.New("provider unavailable")
	provider := &fakeRequestProvider{admit: func(context.Context, authority.RequestAdmission) (authority.Decision, error) {
		return authority.Decision{Evidence: authority.SafeEvidence{LimitDenial: &details}}, providerErr
	}}
	coord := &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{
		{ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provider},
	}}
	result, err := coord.Admit(t.Context(), validRequestAdmission())
	require.ErrorIs(t, err, providerErr)
	require.Empty(t, result.ProviderDecisions)
	require.Nil(t, result.Evidence.LimitDenial)
}

func TestRequestCoordinator_SelectedLeaseDenialCarriage(t *testing.T) {
	detail := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency}
	conc := &fakeConcurrencyProvider{admit: func(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
		return authority.LeaseDecision{Kind: authority.LeaseDeny, Evidence: authority.SafeEvidence{RuleID: "private-rule", LimitDenial: &detail}}, nil
	}}
	coord := &authoritycoord.RequestCoordinator{Concurrency: conc}
	d, err := coord.Admit(t.Context(), validRequestAdmission())
	var denied *authoritycoord.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, authority.DecisionDeny, denied.Decision.Kind)
	require.Equal(t, authority.StageLeaseAdmit, denied.Decision.Stage)
	want := detail
	detail.Reason = aipapi.LimitReasonRate
	require.NotNil(t, denied.Decision.Evidence.LimitDenial)
	require.Equal(t, want, *denied.Decision.Evidence.LimitDenial)
	require.Empty(t, denied.Decision.Evidence.RuleID)
	require.Equal(t, "private-rule", d.Lease.Evidence.RuleID)
	require.Zero(t, conc.released.Load())
}
