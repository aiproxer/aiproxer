package runtime

import (
	"context"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

type limitBenchAuthority struct {
	result authority.Decision
	calls  int
}

func (p *limitBenchAuthority) Admit(context.Context, authority.AttemptAdmission) (authority.Decision, error) {
	p.calls++
	return p.result, nil
}

func (p *limitBenchAuthority) Settle(context.Context, authority.AttemptSettlement) (authority.Settlement, error) {
	return authority.Settlement{}, nil
}

func (p *limitBenchAuthority) Release(context.Context, authority.AttemptRelease) error {
	return nil
}

func (p *limitBenchAuthority) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	p.calls++
	return p.result, nil
}

func (p *limitBenchAuthority) SettleRequest(context.Context, authority.RequestSettlement) (authority.Settlement, error) {
	return authority.Settlement{}, nil
}

func (p *limitBenchAuthority) ReleaseRequest(context.Context, authority.RequestRelease) error {
	return nil
}

func BenchmarkLimitAdmission(b *testing.B) {
	rich := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped,
		PublicLimitID: strings.Repeat("r", 64), Metric: aipapi.LimitMetricTokens, Unit: aipapi.LimitUnitTotalTokens,
		Scope: aipapi.LimitScopeSharedPool, Origin: aipapi.LimitOriginTenantTier, CalendarPeriod: aipapi.LimitCalendarYear, Timezone: "America/Argentina/ComodRivadavia",
		Threshold: math.MaxInt64, ThresholdPresent: true, Observed: math.MaxInt64, ObservedPresent: true,
		MeasurementQuality: aipapi.LimitMeasurementEstimated, RetryAfterSeconds: 86400, RetryEstimated: true,
		Advice: aipapi.LimitAdviceBudgetExhausted,
	}
	host := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassOverload, Reason: aipapi.LimitReasonHostPressure,
		Metric: aipapi.LimitMetricHostPressure, Unit: aipapi.LimitUnitHostPressure, Scope: aipapi.LimitScopeHost,
		RetryAfterSeconds: 2, RetryEstimated: true,
	}
	for _, mode := range []string{"request", "attempt"} {
		for _, tc := range []struct {
			name   string
			result authority.Decision
		}{
			{name: "no_provider"},
			{name: "allow", result: testAllowDecision()},
			{name: "coarse", result: testDenyReasonDecision("rate_limited", nil)},
			{name: "rich", result: testDenyDecision(&rich)},
			{name: "host", result: testDenyDecision(&host)},
		} {
			b.Run(mode+"/"+tc.name, func(b *testing.B) {
				ctx := context.Background()
				provider := &limitBenchAuthority{result: tc.result}
				ex := &Executor{}
				ex.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
				if tc.name != "no_provider" {
					if mode == "request" {
						ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
							ID: testRequestAuthorityProviderID, Class: authoritycoord.PriorityQuotaBudgetRate,
							Provider: &testRequestAuthorityProvider{svc: provider}, Strength: authority.StrengthRequired,
						}}}
					} else {
						installTestAttemptAuthority(ex, provider)
					}
				}
				in := authority.RequestAdmission{
					RequestID: "req", ALegID: "a", IdempotencyKey: "req:req",
					Perspective: metering.PerspectiveCustomer, Lifecycle: metering.LifecycleLogicalRequest,
					Exposure: economics.ExposureBasis{Perspective: metering.PerspectiveCustomer, Boundary: metering.BoundaryFrontendIngress, Lifecycle: metering.LifecycleLogicalRequest},
				}
				bleg := b2bua.BLegRecord{BLegID: "b", Seq: 1}
				call := aipapi.Call{ID: "req", Route: aipapi.RouteIntent{Selector: "backend-1:model-1"}}
				cand := authorityCandidate()
				wantDeny := tc.name != "allow" && tc.name != "no_provider"
				b.ReportAllocs()
				for b.Loop() {
					var err error
					if mode == "request" {
						_, err = ex.RequestCoordinator.Admit(ctx, in)
						if err != nil {
							err = mapRequestAuthorityError(err)
						}
					} else {
						_, err = ex.admitAttemptAuthority(ctx, "trace", "a", bleg, call, cand, accountingpreflight.Decision{}, false)
					}
					if (err != nil) != wantDeny {
						b.Fatalf("admission error: %v, want denial=%v", err, wantDeny)
					}
				}
				wantCalls := b.N
				if tc.name == "no_provider" {
					wantCalls = 0
				}
				if provider.calls != wantCalls {
					b.Fatalf("admissions=%d, want %d", provider.calls, wantCalls)
				}
				b.ReportMetric(float64(provider.calls)/float64(b.N), "admit/op")
			})
		}
	}
}
