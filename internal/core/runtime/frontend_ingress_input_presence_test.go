package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func frontendIngressHolderForInput(t *testing.T, inputTokens *int64) *checkpoint.RequestHolder {
	t.Helper()
	holder := &checkpoint.RequestHolder{}
	if _, err := holder.CaptureOrReuseFrontendIngress(checkpoint.FrontendIngressInput{
		Call: aipapi.Call{
			ID:       "req-ingress-presence",
			Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
		},
		CheckpointID: "customer-request:req-ingress-presence",
		StreamID:     "customer-request:req-ingress-presence",
		Perspective:  metering.PerspectiveCustomer,
		Now:          time.Unix(1, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if inputTokens != nil {
		holder.MergeFrontendIngressQuantities([]metering.Quantity{{
			Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: *inputTokens, Present: true,
		}})
	}
	return holder
}

// outputOnlyProviderUsage mirrors a provider delta that reported only an output
// counter, so its explicit presence set omits input.
func outputOnlyProviderUsage() aipapi.Event {
	return aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		OutputTokens:  7,
		UsagePresence: aipapi.UsagePresence{OutputTokens: true},
		UsageScopes: []aipapi.ScopedUsageDelta{{
			OutputTokens:  7,
			UsagePresence: aipapi.UsagePresence{OutputTokens: true},
			Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
		}},
	}
}

// unmarkedProviderUsage is the local-reconstruction shape: counters without an
// explicit presence set.
func unmarkedProviderUsage() aipapi.Event {
	return aipapi.Event{
		Kind:         aipapi.EventUsageDelta,
		OutputTokens: 7,
		UsageScopes: []aipapi.ScopedUsageDelta{{
			OutputTokens: 7,
			Accounting:   aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
		}},
	}
}

// emitFrontendEgressFact emits the real frontend-egress fact for an already
// prepared customer event, so assertions cover the production projection, not
// just the patched event.
func emitFrontendEgressFact(t *testing.T, holder *checkpoint.RequestHolder, ev aipapi.Event) metering.Fact {
	t.Helper()
	rec := &recordingMeter{}
	ex := &Executor{AccountingRuntime: AccountingRuntime{MeteringRecorder: rec}}
	ex.Now = func() time.Time { return time.Unix(50, 0).UTC() }
	ctx := withMeteringHolder(context.Background(), holder)
	fact, ok := ex.emitFrontendEgressMeteringFact(ctx, "req-ingress-presence", ev)
	if !ok {
		t.Fatal("expected a frontend-egress fact")
	}
	return fact
}

// emitFrontendEgressFactFor applies the ingress input and emits the real
// frontend-egress fact so the assertion covers the production projection, not
// just the patched event.
func emitFrontendEgressFactFor(t *testing.T, holder *checkpoint.RequestHolder, ev aipapi.Event) metering.Fact {
	t.Helper()
	return emitFrontendEgressFact(t, holder, applyFrontendIngressInput(holder, ev))
}

// assertEgressQuantities compares the complete present quantity set of the
// frontend-egress fact: a fix that keeps the input but silently drops a counter
// the provider did report must fail here.
func assertEgressQuantities(t *testing.T, fact metering.Fact, want map[string]int64) {
	t.Helper()
	got := map[string]int64{}
	for _, q := range fact.Quantities {
		if !q.Present {
			t.Fatalf("frontend-egress quantity %q is not present: %+v", q.Component, fact.Quantities)
		}
		if _, dup := got[q.Component]; dup {
			t.Fatalf("frontend-egress quantity %q repeated: %+v", q.Component, fact.Quantities)
		}
		got[q.Component] = q.Value
	}
	if len(got) != len(want) {
		t.Fatalf("frontend-egress quantities mismatch:\n got %v\nwant %v", got, want)
	}
	for component, value := range want {
		if got[component] != value {
			t.Fatalf("frontend-egress quantities mismatch:\n got %v\nwant %v", got, want)
		}
	}
}

func assertEgressFor(t *testing.T, inputTokens *int64, ev aipapi.Event, want map[string]int64) {
	t.Helper()
	assertEgressQuantities(t, emitFrontendEgressFactFor(t, frontendIngressHolderForInput(t, inputTokens), ev), want)
}

// A known ingress input must reach the customer-visible egress fact even when
// the provider usage event carried an explicit presence set without input. The
// provider declared no total, so no total quantity may be invented.
func TestApplyFrontendIngressInput_OutputOnlyPresenceKeepsInputInEgressFact(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, new(int64(42)), outputOnlyProviderUsage(), map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
	})
}

// The unmarked (no presence bits) reconstruction shape must be projected exactly
// as on the pre-fix base: the legacy heuristic carries the nonzero ingress input,
// the provider output and the derived total.
func TestApplyFrontendIngressInput_NoPresenceBitsKeepInputOutputAndTotalInEgressFact(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, new(int64(42)), unmarkedProviderUsage(), map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
		metering.ComponentTotalToken:  49,
	})
}

// A known zero ingress count on an unmarked event keeps the legacy shape: the
// heuristic cannot distinguish a counted zero from an omitted counter, so the
// input stays absent while the provider output and derived total remain.
func TestApplyFrontendIngressInput_UnmarkedKnownZeroIngressStaysLegacy(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, new(int64(0)), unmarkedProviderUsage(), map[string]int64{
		metering.ComponentOutputToken: 7,
		metering.ComponentTotalToken:  7,
	})
}

// An unmarked event without an ingress count keeps the provider output and the
// derived total only.
func TestApplyFrontendIngressInput_UnmarkedNoIngressKeepsProviderCounters(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, nil, unmarkedProviderUsage(), map[string]int64{
		metering.ComponentOutputToken: 7,
		metering.ComponentTotalToken:  7,
	})
}

// A known zero ingress count on an explicit presence set is known evidence and
// stays a present zero, mirroring the nonzero ingress case.
func TestApplyFrontendIngressInput_ExplicitPresenceKeepsKnownZeroInput(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, new(int64(0)), outputOnlyProviderUsage(), map[string]int64{
		metering.ComponentInputToken:  0,
		metering.ComponentOutputToken: 7,
	})
}

// An absent ingress input stays absent: no value, no presence bit, and no
// input_token quantity on the egress fact.
func TestApplyFrontendIngressInput_AbsentIngressStaysAbsent(t *testing.T) {
	t.Parallel()
	assertEgressFor(t, nil, outputOnlyProviderUsage(), map[string]int64{
		metering.ComponentOutputToken: 7,
	})
}

// The injected count is declared present on the client-visible scopes that
// carry it, so the event and its scopes agree about which counters exist.
func TestApplyFrontendIngressInput_ClientVisibleScopesDeclareInputPresence(t *testing.T) {
	t.Parallel()
	ev := applyFrontendIngressInput(frontendIngressHolderForInput(t, new(int64(42))), outputOnlyProviderUsage())
	if !ev.UsagePresence.InputTokens {
		t.Fatalf("event presence must declare the injected input; got %+v", ev.UsagePresence)
	}
	if len(ev.UsageScopes) != 1 {
		t.Fatalf("scopes=%+v", ev.UsageScopes)
	}
	scope := ev.UsageScopes[0]
	if !scope.UsagePresence.InputTokens {
		t.Fatalf("client-visible scope presence must declare the injected input; got %+v", scope.UsagePresence)
	}
	if scope.InputTokens != 42 || scope.TotalTokens != 49 {
		t.Fatalf("client-visible scope input=%d total=%d want 42/49", scope.InputTokens, scope.TotalTokens)
	}
	if ev.TotalTokens != 49 {
		t.Fatalf("event total=%d want 49", ev.TotalTokens)
	}
	// The provider's own declaration about the total stays authoritative: the
	// injection recomputes the value but never invents total presence.
	if ev.UsagePresence.TotalTokens || scope.UsagePresence.TotalTokens {
		t.Fatalf("total presence must stay the provider declaration; got event=%+v scope=%+v", ev.UsagePresence, scope.UsagePresence)
	}
}

// An unmarked event stays unmarked: injecting the ingress value must not convert
// it into explicit-presence mode, which would reinterpret every counter the
// provider omitted a bit for as absent.
func TestApplyFrontendIngressInput_UnmarkedEventStaysLegacy(t *testing.T) {
	t.Parallel()
	ev := applyFrontendIngressInput(frontendIngressHolderForInput(t, new(int64(42))), unmarkedProviderUsage())
	if ev.UsagePresence.Any() {
		t.Fatalf("unmarked event presence must stay unmarked; got %+v", ev.UsagePresence)
	}
	if len(ev.UsageScopes) != 1 {
		t.Fatalf("scopes=%+v", ev.UsageScopes)
	}
	scope := ev.UsageScopes[0]
	if scope.UsagePresence.Any() {
		t.Fatalf("unmarked scope presence must stay unmarked; got %+v", scope.UsagePresence)
	}
	if scope.InputTokens != 42 || scope.TotalTokens != 49 {
		t.Fatalf("client-visible scope input=%d total=%d want 42/49", scope.InputTokens, scope.TotalTokens)
	}
	if ev.InputTokens != 42 || ev.TotalTokens != 49 {
		t.Fatalf("event input=%d total=%d want 42/49", ev.InputTokens, ev.TotalTokens)
	}
}

// A provider-billable scope is neither counted into nor rewritten by the
// customer-plane ingress injection.
func TestApplyFrontendIngressInput_ProviderBillableScopeUntouched(t *testing.T) {
	t.Parallel()
	ev := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		InputTokens:   55,
		OutputTokens:  7,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				OutputTokens:  7,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
			{
				InputTokens:   55,
				OutputTokens:  7,
				UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneProviderBillable},
			},
		},
	}
	assertEgressFor(t, new(int64(42)), ev, map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
	})
}

// A scope-less customer event carries the counters at the event level, so the
// injected presence must be declared there as well.
func TestApplyFrontendIngressInput_ScopeLessEventKeepsInputInEgressFact(t *testing.T) {
	t.Parallel()
	scopeLess := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		OutputTokens:  7,
		UsagePresence: aipapi.UsagePresence{OutputTokens: true},
	}
	assertEgressFor(t, new(int64(42)), scopeLess, map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
	})
}

// The ingress count belongs to the logical request, not to each additive
// client-visible scope. Two marked customer scopes must contribute the ingress
// input once and their output counters additively.
func TestApplyFrontendIngressInput_MultipleClientScopesNoDuplication(t *testing.T) {
	t.Parallel()

	ev := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				OutputTokens:  3,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting: aipapi.UsageAccountingMetadata{
					Plane: aipapi.UsagePlaneClientVisible,
				},
			},
			{
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting: aipapi.UsageAccountingMetadata{
					Plane: aipapi.UsagePlaneClientVisible,
				},
			},
		},
	}

	assertEgressFor(t, new(int64(42)), ev, map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
	})
}

// Mixed presence keeps the ingress count once and the effective explicit mode
// is the union of the retained scopes, whichever scope owns the count.
func TestApplyFrontendIngressInput_MixedMarkedAndUnmarkedClientScopes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		scopes []aipapi.ScopedUsageDelta
	}{
		{
			name: "unmarked owner first",
			scopes: []aipapi.ScopedUsageDelta{
				{
					InputTokens:  5,
					OutputTokens: 3,
					Accounting:   aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
				},
				{
					OutputTokens:  4,
					UsagePresence: aipapi.UsagePresence{OutputTokens: true},
					Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
				},
			},
		},
		{
			name: "marked owner first",
			scopes: []aipapi.ScopedUsageDelta{
				{
					OutputTokens:  3,
					UsagePresence: aipapi.UsagePresence{OutputTokens: true},
					Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
				},
				{
					InputTokens:  5,
					OutputTokens: 4,
					Accounting:   aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertEgressFor(t, new(int64(42)), aipapi.Event{
				Kind:        aipapi.EventUsageDelta,
				UsageScopes: tc.scopes,
			}, map[string]int64{
				metering.ComponentInputToken:  42,
				metering.ComponentOutputToken: 7,
			})
		})
	}
}

// A provider-billable scope neither owns nor receives the ingress count, and
// the customer projection drops it entirely.
func TestApplyFrontendIngressInput_ProviderBillableScopeDoesNotOwnIngressInput(t *testing.T) {
	t.Parallel()
	holder := frontendIngressHolderForInput(t, new(int64(42)))
	ev := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				InputTokens:   55,
				OutputTokens:  3,
				UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneProviderBillable},
			},
			{
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
			{
				OutputTokens:  5,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
		},
	}
	injected := applyFrontendIngressInput(holder, ev)
	if injected.UsageScopes[0] != ev.UsageScopes[0] {
		t.Fatalf("provider-billable scope must stay untouched:\n got %+v\nwant %+v", injected.UsageScopes[0], ev.UsageScopes[0])
	}
	assertEgressQuantities(t, emitFrontendEgressFact(t, holder, injected), map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 9,
	})
}

// Repeated customer projection must stay idempotent: the ingress count is
// already owned by one scope, so re-projecting cannot add it again.
func TestApplyFrontendIngressInput_RepeatedCustomerProjectionKeepsIngressOnce(t *testing.T) {
	t.Parallel()
	holder := frontendIngressHolderForInput(t, new(int64(42)))
	injected := applyFrontendIngressInput(holder, aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				OutputTokens:  3,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
			{
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
		},
	})
	first := customerPlaneUsageEvent(injected)
	second := customerPlaneUsageEvent(first)
	for name, projected := range map[string]aipapi.Event{"first": first, "second": second} {
		if projected.InputTokens != 42 || projected.OutputTokens != 7 {
			t.Fatalf("%s projection counters in=%d out=%d want 42/7", name, projected.InputTokens, projected.OutputTokens)
		}
	}
	assertEgressQuantities(t, emitFrontendEgressFact(t, holder, second), map[string]int64{
		metering.ComponentInputToken:  42,
		metering.ComponentOutputToken: 7,
	})
}

// Output, cache, reasoning, and a provider-declared total presence survive the
// ingress injection across multiple additive client-visible scopes.
func TestApplyFrontendIngressInput_MultipleClientScopesKeepCacheReasoningAndTotal(t *testing.T) {
	t.Parallel()
	ev := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				OutputTokens:     3,
				CacheReadTokens:  2,
				CacheWriteTokens: 1,
				ReasoningTokens:  1,
				UsagePresence: aipapi.UsagePresence{
					OutputTokens:     true,
					CacheReadTokens:  true,
					CacheWriteTokens: true,
					ReasoningTokens:  true,
				},
				Accounting: aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
			{
				OutputTokens:  4,
				TotalTokens:   4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true, TotalTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
		},
	}
	assertEgressFor(t, new(int64(42)), ev, map[string]int64{
		metering.ComponentInputToken:           42,
		metering.ComponentOutputToken:          7,
		metering.ComponentCacheReadInputToken:  2,
		metering.ComponentCacheWriteInputToken: 1,
		metering.ComponentReasoningOutputToken: 1,
		metering.ComponentTotalToken:           49,
	})
}

// A known zero ingress count stays a present zero when multiple client-visible
// scopes already declare explicit presence.
func TestApplyFrontendIngressInput_MultipleClientScopesKeepExplicitZeroInput(t *testing.T) {
	t.Parallel()
	ev := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				OutputTokens:  3,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
			{
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
				Accounting:    aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
			},
		},
	}
	assertEgressFor(t, new(int64(0)), ev, map[string]int64{
		metering.ComponentInputToken:  0,
		metering.ComponentOutputToken: 7,
	})
}
