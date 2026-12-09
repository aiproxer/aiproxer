package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

// panicBinderStream opens successfully then panics in BindEconomicEvidence.
// onBind is an optional hook observing the bind identity before the panic.
type panicBinderStream struct {
	aipapi.ManagedEventStream
	closes  atomic.Int32
	openCtx atomic.Value
	onBind  func(coremetering.ObservationIdentity)
}

func (s *panicBinderStream) BindEconomicEvidence(id coremetering.ObservationIdentity) {
	if s.onBind != nil {
		s.onBind(id)
	}
	panic("binder boom")
}

func (s *panicBinderStream) Close() error {
	s.closes.Add(1)
	return s.ManagedEventStream.Close()
}

// bindPanicRig serves actual requests through existing counting fixtures.
// memSS is the real secure-session store behind ex.SecureSession, kept for
// persisted trace/outcome assertions instead of mock counters.
type bindPanicRig struct {
	ex    *Executor
	prov  *settlementRecordingProvider
	sink  *capturingTerminalUsageSink
	memSS *memory.Store
}

func newBindPanicRig(t *testing.T) *bindPanicRig {
	t.Helper()
	ex, _, _ := setupTestExecutor(t)
	prov := &settlementRecordingProvider{id: "coord-bind-panic"}
	ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{
		ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: prov, Strength: authority.StrengthRequired,
	}}}
	ex.BillingExposureAdmission = stubExposureAdmission{exposure: billingport.CallExposure{AccountID: "acct-bind-panic"}}
	sink := &capturingTerminalUsageSink{}
	ex.TerminalUsageSink = sink
	memSS := memory.New(memory.Options{SimulateDurable: true})
	ex.SecureSession = testSecureManager(t, memSS, ex.Store)
	return &bindPanicRig{ex: ex, prov: prov, sink: sink, memSS: memSS}
}

// canonicalPanicCall is the shared minimal canonical request for binder and
// StoreID panic tests.
func canonicalPanicCall(id, selector string) *aipapi.Call {
	return &aipapi.Call{
		ID:    id,
		Route: aipapi.RouteIntent{Selector: selector},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("panic probe")},
		}},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: aipapi.DeliveryModeStreaming,
		},
	}
}

// TestCanonicalBindingPanic_FailoverClosesStream proves the shared P1
// seam: containment, disposal, launch drain, failover. The poisoned attempt
// persists its trace before the binder; the store holds both attempts.
func TestCanonicalBindingPanic_FailoverClosesStream(t *testing.T) {
	t.Parallel()
	rig := newBindPanicRig(t)
	var sid domain.SessionID
	var sawBefore atomic.Bool
	poisoned := &panicBinderStream{ManagedEventStream: makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "must not surface"}, aipapi.Event{Kind: aipapi.EventResponseFinished})}
	poisoned.onBind = func(id coremetering.ObservationIdentity) {
		evs, _ := rig.memSS.ListAttemptEvidence(context.Background(), sid, domain.ReadOptions{Limit: 100})
		for _, ev := range evs {
			if id.BLegID != "" && ev.Trace.BLegID == id.BLegID {
				sawBefore.Store(true)
			}
		}
	}
	rig.ex.Backends = map[string]execbackend.Backend{
		"badbind": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				poisoned.openCtx.Store(ctx)
				if st, ok := execctx.SecureSessionTurnFromContext(ctx); ok {
					sid = st.SessionID
				}
				return poisoned, nil
			},
		},
		"good": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "good output"}, aipapi.Event{Kind: aipapi.EventResponseFinished}), nil
			},
		},
	}
	ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-bind-panic"})
	stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bind-panic-canonical", "badbind:m|good:m"))
	require.NoError(t, err, "binder panic must fail over to good")
	first, err := stream.Recv(ctx)
	require.NoError(t, err)
	require.Equal(t, "good output", first.Delta)
	require.NoError(t, stream.Close())

	require.Equal(t, int32(1), poisoned.closes.Load(), "poisoned canonical stream must close once")
	stashed, ok := poisoned.openCtx.Load().(context.Context)
	require.True(t, ok && stashed.Err() != nil, "poisoned canonical launch must drain")
	require.True(t, sawBefore.Load(), "poisoned opening must precede its binder in real store")
	evs, err := rig.memSS.ListAttemptEvidence(context.Background(), sid, domain.ReadOptions{Limit: 100})
	require.NoError(t, err)
	require.Len(t, evs, 2, "poisoned attempt plus failover persist one trace each")
	require.NotEqual(t, evs[0].Trace.BLegID, evs[1].Trace.BLegID)
	for _, ev := range evs {
		require.NotEmpty(t, ev.Trace.BLegID)
		require.Equal(t, ev.Trace.BLegID, ev.Outcome.BLegID, "each trace owns its outcome")
	}
}

// Every fallible identity resolver must finish before exposure admission.
func TestBillingIdentityCallbackPanic_PrecedesExposureAdmission(t *testing.T) {
	t.Parallel()
	panicRef := func(context.Context, aipapi.Call) usageevidence.VersionRef { panic("identity callback failed") }
	for name, tc := range map[string]struct {
		id BillingIdentity
	}{
		"store":   {id: BillingIdentity{StoreID: func(context.Context) string { panic("store callback failed") }}},
		"account": {id: BillingIdentity{AccountID: func(context.Context, aipapi.Call) string { panic("account callback failed") }}},
		"pricing": {id: BillingIdentity{CustomerPricingRef: panicRef}},
		"policy":  {id: BillingIdentity{ChargePolicyRef: panicRef}},
	} {
		t.Run(name, func(t *testing.T) {
			ex := TestExecutor()
			ex.BillingIdentity = tc.id
			admissions := 0
			ex.BillingExposureAdmission = exposureAdmissionFunc(func(context.Context, BillingExposureAdmissionInput) (billingport.CallExposure, error) {
				admissions++
				return billingport.CallExposure{AccountID: "direct-account"}, nil
			})
			prep := &preparedRequest{call: &aipapi.Call{ID: "direct-call"}, identity: &identityBoundTurn{traceID: "direct-trace", aLeg: b2bua.ALegRecord{ALegID: "direct-a"}}}
			require.NoError(t, stampBillingCallID(prep))
			err := ex.authorizeBillingOnce(context.Background(), prep, &routePlanState{})
			require.ErrorIs(t, err, ErrBillingAdmissionDenied)
			var panicErr *safety.PanicError
			require.ErrorAs(t, err, &panicErr)
			require.Zero(t, admissions, "fallible identity resolution must precede admission")
			require.False(t, prep.billingIdentityStamped)
		})
	}
}

// TestCanonicalStoreIDPanic_FailsClosedWithGuardCleanup proves the inherited
// canonical exception-safety gap: a panicking StoreID resolver after
// request-authority admission returns a typed fail-closed error, releases the
// acquired authority exactly once, and runs no backend.
func TestCanonicalStoreIDPanic_FailsClosedWithGuardCleanup(t *testing.T) {
	t.Parallel()
	rig := newBindPanicRig(t)
	rig.ex.BillingIdentity.StoreID = func(context.Context) string { panic("store identity boom") }
	var backendCalls atomic.Int32
	rig.ex.Backends = map[string]execbackend.Backend{
		"never": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				backendCalls.Add(1)
				return makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventResponseFinished}), nil
			},
		},
	}
	ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-store-panic-canonical"})
	_, execErr := rig.ex.Execute(ctx, canonicalPanicCall("call-store-panic-canonical", "never:m"))
	require.ErrorIs(t, execErr, ErrBillingAdmissionDenied, "want fail-closed admission error")
	var pe *safety.PanicError
	require.True(t, errors.As(execErr, &pe), "want typed panic error, got %T: %v", execErr, execErr)
	require.Equal(t, int32(0), backendCalls.Load(), "no backend may run after StoreID failure")
	admit, _, release := rig.prov.Counts()
	require.Equal(t, 1, admit, "request authority must be acquired once")
	require.Equal(t, 1, release, "acquired authority must be released once via guard cleanup")
}

func TestBillingIdentityFallbacks_FreezeBeforeAdmission(t *testing.T) {
	t.Parallel()
	for _, authoritative := range []bool{false, true} {
		ex := TestExecutor()
		fallback := billingport.CallExposure{AccountID: "fallback-account", PricingRef: usageevidence.VersionRef{ID: "fallback-pricing", Version: "1"}, ChargePolicyRef: usageevidence.VersionRef{ID: "fallback-policy", Version: "1"}}
		want := fallback
		if authoritative {
			want = billingport.CallExposure{AccountID: "admitted-account", PricingRef: usageevidence.VersionRef{ID: "admitted-pricing", Version: "2"}, ChargePolicyRef: usageevidence.VersionRef{ID: "admitted-policy", Version: "2"}}
		}
		pricingCalls, policyCalls := 0, 0
		ex.BillingIdentity = BillingIdentity{
			WireBounded: true,
			AccountID:   func(context.Context, aipapi.Call) string { return fallback.AccountID },
			CustomerPricingRef: func(context.Context, aipapi.Call) usageevidence.VersionRef {
				pricingCalls++
				return fallback.PricingRef
			},
			ChargePolicyRef: func(context.Context, aipapi.Call) usageevidence.VersionRef {
				policyCalls++
				return fallback.ChargePolicyRef
			},
		}
		ex.BillingExposureAdmission = exposureAdmissionFunc(func(context.Context, BillingExposureAdmissionInput) (billingport.CallExposure, error) {
			require.Equal(t, [2]int{1, 1}, [2]int{pricingCalls, policyCalls}, "callbacks must finish before admission")
			fallback = billingport.CallExposure{AccountID: "too-late"}
			if authoritative {
				return want, nil
			}
			return billingport.CallExposure{}, nil
		})
		prep := &preparedRequest{call: &aipapi.Call{ID: "fallback-call"}, identity: &identityBoundTurn{traceID: "fallback-trace", aLeg: b2bua.ALegRecord{ALegID: "fallback-a"}}}
		require.NoError(t, stampBillingCallID(prep))
		var got billingport.CallExposure
		require.NoError(t, ex.authorizeBillingOnce(context.Background(), prep, &routePlanState{}))
		require.True(t, prep.billingIdentityStamped)
		got = prep.billingExposure
		require.Equal(t, want, got, "authoritative=%t", authoritative)
		require.Equal(t, [2]int{1, 1}, [2]int{pricingCalls, policyCalls}, "no callback may run after admission")
	}
}

// TestStampBillingStoreID_NilEmptyExactlyOnce preserves the ordinary contract:
// nil/empty resolvers stay an explicit absence, stamped once, never re-resolved.
func TestStampBillingStoreID_NilEmptyExactlyOnce(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	for name, resolve := range map[string]func(context.Context) string{
		"nil":   nil,
		"blank": func(context.Context) string { calls.Add(1); return "  " },
	} {
		ex := &Executor{}
		ex.BillingIdentity.StoreID = resolve
		prep := &preparedRequest{}
		require.NoError(t, ex.stampBillingStoreID(context.Background(), prep), name)
		require.True(t, prep.billingStoreIDStamped, name)
		require.Empty(t, prep.billingStoreID, name)
		require.NoError(t, ex.stampBillingStoreID(context.Background(), prep), name)
	}
	require.Equal(t, int32(1), calls.Load(), "resolver runs exactly once")
}
