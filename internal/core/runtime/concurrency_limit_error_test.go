package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestMapRequestAuthorityError_ConcurrencyLimitIsClientSafe(t *testing.T) {
	t.Parallel()
	err := mapRequestAuthorityError(&authoritycoord.DeniedError{
		ProviderID: "concurrency",
		Decision:   authority.Decision{Kind: authority.DecisionDeny, Stage: authority.StageLeaseAdmit},
	})
	requireLimitDenial(t, err, aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency, Metric: aipapi.LimitMetricActiveRequests, Unit: aipapi.LimitUnitActiveRequests})
	require.EqualError(t, err, "active request limit reached")
}

func TestMapRequestAuthorityError_PreservesUnavailableProviderDecision(t *testing.T) {
	t.Parallel()
	cause := errors.New("quota reader canceled")
	decision := authority.Decision{
		Kind:       authority.DecisionDeny,
		ProviderID: "quota",
		Stage:      authority.StageRequestAdmit,
		Readiness:  authority.ReadinessUnavailable,
		Evidence: authority.SafeEvidence{
			Category: "provider_quota",
			Code:     "telemetry_unavailable",
			Attrs:    map[string]string{"evidence_status": "unavailable"},
		},
	}
	input := &authoritycoord.UnavailableError{ProviderID: "quota", Err: cause, Decision: decision}

	mapped := mapRequestAuthorityError(input)
	var got *authoritycoord.UnavailableError
	if !errors.As(mapped, &got) {
		t.Fatalf("mapped error=%T %v must retain UnavailableError", mapped, mapped)
	}
	if !errors.Is(mapped, cause) {
		t.Fatalf("mapped error=%v must retain reader cause", mapped)
	}
	if got.Decision.Kind != authority.DecisionDeny || got.Decision.Readiness != authority.ReadinessUnavailable {
		t.Fatalf("mapped decision=%+v", got.Decision)
	}
	if got.Decision.Evidence.Category != "provider_quota" || got.Decision.Evidence.Attrs["evidence_status"] != "unavailable" {
		t.Fatalf("mapped evidence=%+v", got.Decision.Evidence)
	}
}

func TestAdmitRequestAuthorityOnce_ConcurrencyDenyMaps(t *testing.T) {
	t.Parallel()
	conc := &denyConcurrency{}
	ex := &Executor{
		AccountingRuntime: AccountingRuntime{
			RequestCoordinator: &authoritycoord.RequestCoordinator{Concurrency: conc},
		},
	}
	_, err := ex.admitRequestAuthorityOnce(context.Background(), "req-deny", "a1", "t1", scope.PrincipalScopeView{
		PrincipalID: scope.Known("alice"),
	})
	if !aipapi.IsPolicyDenied(err) {
		t.Fatalf("want policy denied, got %v", err)
	}
}

type denyConcurrency struct{}

func (denyConcurrency) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{
		Kind: authority.LeaseDeny,
		Evidence: authority.SafeEvidence{
			Category: "concurrency_limit",
			Code:     "capacity_exceeded",
			Message:  "active request limit reached",
		},
	}, nil
}

func (denyConcurrency) RenewLease(context.Context, authority.LeaseRenew) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{}, nil
}
func (denyConcurrency) ReleaseLease(context.Context, authority.LeaseRelease) error { return nil }
func (denyConcurrency) QueryLeases(context.Context, authority.LeaseQuery) (authority.LeasePage, error) {
	return authority.LeasePage{}, nil
}

func TestMapRequestAuthorityError_UnavailableWrapsDenial(t *testing.T) {
	input := &authoritycoord.UnavailableError{ProviderID: "quota", Err: &authoritycoord.DeniedError{
		ProviderID: "concurrency",
		Decision:   authority.Decision{Kind: authority.DecisionDeny, Stage: authority.StageLeaseAdmit},
	}}
	require.ErrorIs(t, mapRequestAuthorityError(input), input)
}

type limitLeaseProvider struct {
	recordingConcurrency
	decision authority.LeaseDecision
	err      error
}

func (p *limitLeaseProvider) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	p.admitCount.Add(1)
	return p.decision, p.err
}

func TestExecute_ConcurrencyLeaseLimitDenial(t *testing.T) {
	coarse := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency, Metric: aipapi.LimitMetricActiveRequests, Unit: aipapi.LimitUnitActiveRequests}
	rich := coarse
	rich.Disclosure, rich.PublicLimitID, rich.Scope = aipapi.LimitDisclosureScoped, "concurrent-user", aipapi.LimitScopeUser
	rich.Threshold, rich.ThresholdPresent = 1, true
	refusal, err := aipapi.NewLimitDenialError(rich)
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		details   *aipapi.LimitDenialDetails
		err       error
		hold      string
		setID     string
		readiness authority.Readiness
		want      aipapi.LimitDenialDetails
	}{
		{name: "legacy empty", want: coarse},
		{name: "selected detail", details: &rich, want: rich},
		{name: "provider error", details: &rich, err: refusal},
		{name: "malformed lease denial", details: &rich, hold: "private-claimed"},
		{name: "malformed set-only denial", details: &rich, setID: "private-set"},
		{name: "unavailable readiness", readiness: authority.ReadinessUnavailable},
		{name: "disabled readiness with stale detail", details: &rich, readiness: authority.ReadinessDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease := &limitLeaseProvider{decision: authority.LeaseDecision{
				Kind: authority.LeaseDeny, LeaseID: tc.hold, SetID: tc.setID, Readiness: tc.readiness,
				Evidence: authority.SafeEvidence{RuleID: "cls_private", Message: "private tenant", LimitDenial: tc.details},
			}, err: tc.err}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, nil)
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Concurrency: lease}
			stream, err := ex.Execute(t.Context(), limitTestCall(aipapi.DeliveryModeNonStreaming))
			require.Nil(t, stream)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "cls_private")
			require.NotContains(t, err.Error(), "private tenant")
			require.NotContains(t, err.Error(), "private-set")
			if tc.want.Class != "" {
				requireLimitDenial(t, err, tc.want)
			} else {
				require.True(t, aipapi.IsPolicyFailure(err), "got %v", err)
				require.ErrorContains(t, err, "concurrency authority unavailable")
				if tc.err != nil {
					require.ErrorIs(t, err, tc.err)
					var unavailable *authoritycoord.UnavailableError
					require.ErrorAs(t, err, &unavailable)
				} else {
					_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
					require.False(t, isLimit)
					require.NotErrorIs(t, err, aipapi.ErrPolicyDenied)
				}
				if tc.setID != "" {
					var unavailable *authoritycoord.UnavailableError
					require.ErrorAs(t, err, &unavailable)
				}
			}
			require.Zero(t, backend.openCalls.Load())
			require.EqualValues(t, 1, lease.admitCount.Load())
			if tc.hold != "" {
				require.EqualValues(t, 1, lease.released.Load())
			} else {
				require.Zero(t, lease.released.Load())
			}
		})
	}
}
