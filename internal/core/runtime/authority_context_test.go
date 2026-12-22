package runtime

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

type blockingRequestProvider struct {
	calls int
	fn    func(context.Context) error
}

func (p *blockingRequestProvider) AdmitRequest(ctx context.Context, _ authority.RequestAdmission) (authority.Decision, error) {
	p.calls++
	if err := p.fn(ctx); err != nil {
		return authority.Decision{}, err
	}
	return authority.Decision{Kind: authority.DecisionAllow}, nil
}

func (p *blockingRequestProvider) SettleRequest(_ context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (p *blockingRequestProvider) ReleaseRequest(context.Context, authority.RequestRelease) error {
	return nil
}

type blockingAttemptProvider struct {
	calls int
	fn    func(context.Context) error
}

func (p *blockingAttemptProvider) AdmitAttempt(ctx context.Context, _ authority.AttemptAdmission) (authority.Decision, error) {
	p.calls++
	if err := p.fn(ctx); err != nil {
		return authority.Decision{}, err
	}
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle: "blocking-h", Kind: authority.ReservationQuota,
			Quantity: &metering.Quantity{Component: metering.ComponentRequest, Unit: metering.UnitCount, Value: 1, Present: true},
		}},
	}, nil
}

func (p *blockingAttemptProvider) PreviewAttempt(ctx context.Context, _ authority.AttemptAdmission) (authority.Decision, error) {
	p.calls++
	if err := p.fn(ctx); err != nil {
		return authority.Decision{}, err
	}
	return authority.Decision{Kind: authority.DecisionAllow}, nil
}

func (p *blockingAttemptProvider) SettleAttempt(_ context.Context, in authority.AttemptSettlement) (authority.Settlement, error) {
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (p *blockingAttemptProvider) ReleaseAttempt(context.Context, authority.AttemptRelease) error {
	return nil
}

func TestAuthorityAdmission_LiveContextTerminationIsNotUnavailable(t *testing.T) {
	for _, stage := range []string{"request", "attempt", "preview"} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deadline=%t", stage, deadline), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ex, backend, _ := newAuthorityRuntimeTestExecutor(t, nil)
					ctx, cancel := context.WithCancel(t.Context())
					if deadline {
						cancel()
						ctx, cancel = context.WithTimeout(t.Context(), time.Second)
					}
					defer cancel()
					block := func(context.Context) error {
						if !deadline {
							cancel()
						}
						<-ctx.Done()
						return fmt.Errorf("private authority diagnostic: %w", ctx.Err())
					}
					var calls int
					call := limitTestCall(aipapi.DeliveryModeStreaming)
					var err error
					switch stage {
					case "request":
						provider := &blockingRequestProvider{fn: block}
						ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
							ID: "blocking-request", Class: authoritycoord.PriorityQuotaBudgetRate,
							Provider: provider, Strength: authority.StrengthRequired,
						}}}
						_, err = ex.admitRequestAuthorityOnce(ctx, call.ID, "a", "trace", scope.PrincipalScopeView{})
						calls = provider.calls
					case "attempt":
						provider := &blockingAttemptProvider{fn: block}
						ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
							ID: "blocking-attempt", Class: authoritycoord.AttemptPriorityHardSpend,
							Provider: provider, Strength: authority.StrengthRequired,
						}}}
						_, err = ex.admitAttemptAuthority(ctx, "trace", "a", b2bua.BLegRecord{BLegID: "b", Seq: 1}, *call, authorityCandidate(), accountingpreflight.Decision{}, false)
						calls = provider.calls
					default:
						provider := &blockingAttemptProvider{fn: block}
						ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
							ID: "blocking-preview", Class: authoritycoord.AttemptPriorityHardSpend,
							Provider: provider, Strength: authority.StrengthRequired,
						}}}
						_, ran, previewErr := ex.previewAndApplyAttemptClamps(ctx, call, authorityCandidate(), "a", "b")
						require.True(t, ran)
						err = previewErr
						calls = provider.calls
					}
					require.ErrorIs(t, err, ctx.Err())
					var unavailable *authoritycoord.UnavailableError
					require.NotErrorAs(t, err, &unavailable)
					require.False(t, aipapi.IsPolicyFailure(err), "live context termination became policy failure: %v", err)
					require.EqualValues(t, 1, calls)
					require.Zero(t, backend.openCalls.Load())
				})
			})
		}
	}
}
