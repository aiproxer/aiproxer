package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// An absent frontend-ingress count must reach usage authority as "no amount".
// A present zero would bypass Enterprise's missing-basis -> unavailable path and
// turn unknown evidence into a real reservation of 0.
func TestExposureInputTokensAbsentHasNoAmount(t *testing.T) {
	t.Parallel()
	got := exposureInputTokens(economics.ExposureBasis{
		Perspective: metering.PerspectiveCustomer,
		Boundary:    metering.BoundaryFrontendIngress,
		Lifecycle:   metering.LifecycleLogicalRequest,
		Quantities: []metering.Quantity{{
			Component: metering.ComponentRequest, Unit: metering.UnitCount, Value: 1, Present: true,
		}},
	})
	if got.Unit != "" || got.Value != 0 {
		t.Fatalf("absent input_token -> %+v, want the zero (no-unit) amount", got)
	}
}

// A present count keeps the exact amount the ingress exposure carried.
func TestExposureInputTokensPresentKeepsAmount(t *testing.T) {
	t.Parallel()
	got := exposureInputTokens(economics.ExposureBasis{
		Quantities: []metering.Quantity{{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 42, Present: true}},
	})
	if got.Unit != usagelimit.AmountUnitInputTokens || got.Value != 42 {
		t.Fatalf("present input_token -> %+v, want 42 input_tokens", got)
	}
}

// A failed or disabled preflight count is not a zero-token attempt: the
// attempt-stage quantities must leave input absent so a consumer cannot select
// 0 as evidence.
func TestAttemptRatingQuantitiesOmitUnknownInput(t *testing.T) {
	t.Parallel()
	out := 8
	got := attemptRatingQuantities(accountingpreflight.Decision{
		CountUnavailable:        true,
		AdjustedMaxOutputTokens: &out,
	})
	for _, q := range got {
		if q.Component == metering.ComponentInputToken {
			t.Fatalf("unavailable count must not yield input_token: %+v", got)
		}
	}
	if len(got) != 1 || got[0].Component != metering.ComponentOutputToken || got[0].Value != 8 {
		t.Fatalf("quantities = %+v, want only the explicit output bound", got)
	}
}

func TestAttemptRatingQuantitiesKeepKnownInput(t *testing.T) {
	t.Parallel()
	got := attemptRatingQuantities(accountingpreflight.Decision{
		Count: accountingapp.CountResult{InputTokens: 12},
	})
	if len(got) != 1 || got[0].Component != metering.ComponentInputToken || got[0].Value != 12 || !got[0].Present {
		t.Fatalf("known count quantities = %+v, want a present 12-token input", got)
	}
}

func TestAttemptAuthorityRequestAmountUnknownHasNoAmount(t *testing.T) {
	t.Parallel()
	got := attemptAuthorityRequestAmount(accountingpreflight.Decision{CountUnavailable: true})
	if got.Unit != "" || got.Value != 0 {
		t.Fatalf("unknown count request amount = %+v, want the zero amount", got)
	}
	known := attemptAuthorityRequestAmount(accountingpreflight.Decision{Count: accountingapp.CountResult{InputTokens: 7}})
	if known.Unit != usagelimit.AmountUnitInputTokens || known.Value != 7 {
		t.Fatalf("known count request amount = %+v, want 7 input_tokens", known)
	}
}

func TestAttemptAuthorityPreflightUsageUnknownHasNoInputBasis(t *testing.T) {
	t.Parallel()
	usage := attemptAuthorityPreflightUsage(accountingpreflight.Decision{CountUnavailable: true})
	if _, ok := usage.AmountForUnit(usagelimit.AmountUnitInputTokens); ok {
		t.Fatal("unknown count must not expose an input-token preflight basis")
	}
	known := attemptAuthorityPreflightUsage(accountingpreflight.Decision{Count: accountingapp.CountResult{InputTokens: 5}})
	if got, ok := known.AmountForUnit(usagelimit.AmountUnitInputTokens); !ok || got.Value != 5 {
		t.Fatalf("known count preflight basis = %+v ok=%v, want 5", got, ok)
	}
}

// The canonical attempt stage must not fabricate a present-zero backend-ingress
// input when the preflight count failed or is disabled.
func TestBackendIngressEnrichmentOmitsUnknownInput(t *testing.T) {
	t.Parallel()
	qs := backendIngressQuantitiesForDecision(accountingpreflight.Decision{CountUnavailable: true})
	for _, q := range qs {
		if q.Component == metering.ComponentInputToken && q.Present {
			t.Fatalf("backend ingress input_token present for an unknown count: %+v", qs)
		}
	}
	out := 4
	qs = backendIngressQuantitiesForDecision(accountingpreflight.Decision{
		CountUnavailable:        true,
		AdjustedMaxOutputTokens: &out,
	})
	if len(qs) != 1 || qs[0].Component != metering.ComponentOutputToken || qs[0].Value != 4 {
		t.Fatalf("backend ingress quantities = %+v, want only the output bound", qs)
	}
	qs = backendIngressQuantitiesForDecision(accountingpreflight.Decision{Count: accountingapp.CountResult{InputTokens: 3}})
	if len(qs) != 1 || qs[0].Component != metering.ComponentInputToken || qs[0].Value != 3 || !qs[0].Present {
		t.Fatalf("known count backend-ingress quantities = %+v, want present 3 input", qs)
	}
}

// Settlement must not record a fabricated zero when no fact carries the
// reserved unit: final usage stays absent so the store keeps its conservative
// estimated-usage fallback.
func TestAttemptSettleInputUnknownFinalUsageStaysAbsent(t *testing.T) {
	t.Parallel()
	in := authority.AttemptSettlement{
		RequestID: "req-settle",
		Reservations: []authority.Reservation{{
			Handle: "res-1",
			RuleID: "rule-in",
			Quantity: &metering.Quantity{
				Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 10, Present: true,
			},
		}},
		Facts: []metering.Fact{{
			Perspective: metering.PerspectiveOperator,
			Boundary:    metering.BoundaryBackendEgress,
			Quantities:  []metering.Quantity{{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 5, Present: true}},
		}},
	}
	got := attemptSettleInput(in)
	if got.FinalUsagePresent {
		t.Fatalf("settle must not mark a unit-only amount present: %+v", got.FinalUsage)
	}
	if got.FinalUsage.Unit != "" || got.FinalUsage.Value != 0 {
		t.Fatalf("settle final usage = %+v, want the absent amount", got.FinalUsage)
	}
}

func TestAttemptSettleInputKnownFinalUsageStaysPresent(t *testing.T) {
	t.Parallel()
	in := authority.AttemptSettlement{
		RequestID: "req-settle",
		Reservations: []authority.Reservation{{
			Handle: "res-1",
			RuleID: "rule-in",
			Quantity: &metering.Quantity{
				Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 10, Present: true,
			},
		}},
		Facts: []metering.Fact{{
			Perspective: metering.PerspectiveOperator,
			Boundary:    metering.BoundaryBackendEgress,
			Quantities:  []metering.Quantity{{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 7, Present: true}},
		}},
	}
	got := attemptSettleInput(in)
	if !got.FinalUsagePresent || got.FinalUsage.Unit != usagelimit.AmountUnitInputTokens || got.FinalUsage.Value != 7 {
		t.Fatalf("known final usage = %+v present=%v, want 7 input_tokens present", got.FinalUsage, got.FinalUsagePresent)
	}
}

// The request adapter is the only bridge from the ingress exposure into the
// usage-authority input: an absent input_token must reach it as "no amount",
// not as a unit-bearing zero.
func TestRequestAdapterPassesAbsentIngressCountAsNoAmount(t *testing.T) {
	t.Parallel()
	svc := &recordingAuthorityService{admitResult: usagelimit.AdmissionResult{Allowed: true}}
	adapter := newUsageAuthorityProviderAdapter(svc)
	if _, err := adapter.AdmitRequest(context.Background(), authority.RequestAdmission{
		RequestID:   "req-1",
		Perspective: metering.PerspectiveCustomer,
		Lifecycle:   metering.LifecycleLogicalRequest,
		Exposure: economics.ExposureBasis{
			Perspective: metering.PerspectiveCustomer,
			Boundary:    metering.BoundaryFrontendIngress,
			Lifecycle:   metering.LifecycleLogicalRequest,
			Quantities: []metering.Quantity{{
				Component: metering.ComponentRequest, Unit: metering.UnitCount, Value: 1, Present: true,
			}},
		},
	}); err != nil {
		t.Fatalf("AdmitRequest: %v", err)
	}
	got := svc.lastAdmit()
	if got.Request.Unit != "" || got.Request.Value != 0 {
		t.Fatalf("adapter Request = %+v, want no amount", got.Request)
	}
	if _, ok := checkpoint.QuantityComponentValue(got.Exposure.Quantities, metering.ComponentInputToken); ok {
		t.Fatalf("adapter exposure invented an input_token: %+v", got.Exposure.Quantities)
	}
}

// The attempt adapter carries a failed/disabled preflight count as an
// unavailable preflight basis so a rule cannot select a fabricated zero.
func TestAttemptAdapterMarksUnknownPreflightBasis(t *testing.T) {
	t.Parallel()
	svc := &recordingAuthorityService{admitResult: usagelimit.AdmissionResult{Allowed: true}}
	adapter := newUsageAuthorityProviderAdapter(svc)
	if _, err := adapter.AdmitAttempt(context.Background(), authority.AttemptAdmission{
		RequestID: "req-1",
		AttemptID: "b-1",
		BLegID:    "b-1",
		BackendID: "backend-1",
		Model:     "model-1",
	}); err != nil {
		t.Fatalf("AdmitAttempt: %v", err)
	}
	got := svc.lastAdmit()
	if _, ok := got.PreflightUsage.AmountForUnit(usagelimit.AmountUnitInputTokens); ok {
		t.Fatalf("attempt preflight basis invented input tokens: %+v", got.PreflightUsage)
	}
	if got.Request.Unit != "" {
		t.Fatalf("attempt Request = %+v, want no amount", got.Request)
	}
}

// The attempt-stage admission input the usage authority sees must carry no
// input amount and no input preflight basis when the preflight count failed.
func TestAttemptAdmissionInputUnknownCountHasNoInputBasis(t *testing.T) {
	t.Parallel()
	ex := &Executor{}
	call := aipapi.Call{ID: "req-att"}
	in := attemptAuthorityAdmissionInput(context.Background(), "trace-att", "a-1",
		b2bua.BLegRecord{BLegID: "b-1", Seq: 1}, call, authorityCandidate(),
		accountingpreflight.Decision{CountUnavailable: true}, true)
	if in.Request.Unit != "" || in.Request.Value != 0 {
		t.Fatalf("Request = %+v, want no amount", in.Request)
	}
	if _, ok := in.PreflightUsage.AmountForUnit(usagelimit.AmountUnitInputTokens); ok {
		t.Fatalf("PreflightUsage exposed an input basis: %+v", in.PreflightUsage)
	}
	if len(in.Exposure.Quantities) != 0 {
		t.Fatalf("Exposure.Quantities = %+v, want no fabricated input", in.Exposure.Quantities)
	}
	_ = ex
}
