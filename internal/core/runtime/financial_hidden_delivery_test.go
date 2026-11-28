package runtime

// BF105: delivery attribution is independent of chargeability. A hidden
// thinker leg completes normally and is billed as an attributable B-leg, but it
// is never the client-surfaced leg of the turn. These subtests assert the
// neutral surfaced/closure facts the attempt terminal owner records; the
// Enterprise composition test owns the money outcome. No store is involved
// here, so there is no SQLite/PostgreSQL pair: nothing on this path persists.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// bf105Ledger captures the neutral terminal facts the production owner emits:
// one row per attempt-terminal leg and one row per request-terminal closure.
type bf105Ledger struct {
	mu       sync.Mutex
	closures []usageevidence.CallUsageRecord
	legs     []usageevidence.CallLegUsageRecord
}

func (l *bf105Ledger) sink() testTerminalSink {
	return testTerminalSink{
		appendCall: func(_ context.Context, record usageevidence.CallUsageRecord) error {
			l.mu.Lock()
			l.closures = append(l.closures, record)
			l.mu.Unlock()
			return nil
		},
		appendLeg: func(_ context.Context, record usageevidence.CallLegUsageRecord) error {
			sealed, err := record.Seal()
			if err != nil {
				return err
			}
			l.mu.Lock()
			l.legs = append(l.legs, sealed)
			l.mu.Unlock()
			return nil
		},
	}
}

func (l *bf105Ledger) snapshot() ([]usageevidence.CallUsageRecord, []usageevidence.CallLegUsageRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]usageevidence.CallUsageRecord(nil), l.closures...), append([]usageevidence.CallLegUsageRecord(nil), l.legs...)
}

func bf105WireBilling(ex *Executor, ledger *bf105Ledger) {
	ex.BillingIdentity = testBillingIdentity()
	ex.BillingCreditGate = creditGateFunc(func(context.Context, string) error { return nil })
	ex.BillingExposureAdmission = exposureAdmissionFunc(func(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
		return billingport.CallExposure{
			AccountID:       "acct",
			CallID:          in.CallID,
			PricingRef:      usageevidence.VersionRef{ID: "pricing:test", Version: "1"},
			ChargePolicyRef: usageevidence.VersionRef{ID: "policy:test", Version: "1"},
			Status:          billingport.ExposureOpen,
		}, nil
	})
	ex.TerminalUsageSink = ledger.sink()
}

func bf105ServeCall(t *testing.T, ex *Executor, call *aipapi.Call) {
	t.Helper()
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatalf("Collect: %v", err)
	}
}

// bf105ClosureForCall returns the one closure of callID and fails on a missing
// or duplicate root closure.
func bf105ClosureForCall(t *testing.T, closures []usageevidence.CallUsageRecord, callID usageevidence.BillingCallID) usageevidence.CallUsageRecord {
	t.Helper()
	var found []usageevidence.CallUsageRecord
	for _, closure := range closures {
		if closure.CallID == callID {
			found = append(found, closure)
		}
	}
	if len(found) != 1 {
		t.Fatalf("root closures for call %s = %d, want exactly one", callID, len(found))
	}
	return found[0]
}

func bf105LegsForCall(legs []usageevidence.CallLegUsageRecord, callID usageevidence.BillingCallID) []usageevidence.CallLegUsageRecord {
	var found []usageevidence.CallLegUsageRecord
	for _, leg := range legs {
		if leg.CallID == callID {
			found = append(found, leg)
		}
	}
	return found
}

func TestFinancialSafetyBF105(t *testing.T) {
	t.Run("hidden", func(t *testing.T) {
		caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
		transport := aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
			Operation: aipapi.OperationOpenAIChatCompletions,
			Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
		})
		var thinkerOpens, executorOpens atomic.Int32
		backends := map[string]execbackend.Backend{
			"thinker-be": {
				Caps: caps, TransportCaps: transport,
				Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					thinkerOpens.Add(1)
					return testThinkerMemoStream("plan"), nil
				},
			},
			"exec-be": {
				Caps: caps, TransportCaps: transport,
				Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					executorOpens.Add(1)
					return testExecutorTextStream("answer"), nil
				},
			},
		}
		ex, _ := testInterleavedExecutor(t, backends)
		ledger := &bf105Ledger{}
		bf105WireBilling(ex, ledger)

		selector := "[thinker]thinker-be:m^exec-be:m"
		first := &aipapi.Call{
			Session:  aipapi.SessionRef{AuthoritativeSessionID: "sess-bf105", ContinuityKey: "sess-bf105"},
			Route:    aipapi.RouteIntent{Selector: selector},
			Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
		}
		bf105ServeCall(t, ex, first)

		second := &aipapi.Call{
			Session:  aipapi.SessionRef{AuthoritativeSessionID: "sess-bf105", ContinuityKey: "sess-bf105"},
			Route:    aipapi.RouteIntent{Selector: selector},
			Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("again")}}},
		}
		resumeTestInterleavedCall(first, second)
		bf105ServeCall(t, ex, second)

		if got := thinkerOpens.Load(); got != 1 {
			t.Fatalf("thinker opens = %d, want exactly one hidden thinker leg", got)
		}
		if got := executorOpens.Load(); got != 2 {
			t.Fatalf("executor opens = %d, want one per served turn", got)
		}

		closures, legs := ledger.snapshot()
		if len(closures) != 2 {
			t.Fatalf("root closures = %d, want one per served turn", len(closures))
		}
		if len(legs) != 3 {
			t.Fatalf("terminal leg rows = %d, want executor, thinker and executor", len(legs))
		}

		// Every closure must join its full expected B-leg set: one complete root
		// closure per served turn, with no missing or extra root closure.
		for _, closure := range closures {
			complete, err := usageevidence.JoinCompleteCall(closure, legs)
			if err != nil {
				t.Fatalf("closure %s is not complete: %v", closure.CallID, err)
			}
			if len(complete.Legs) != len(closure.ExpectedBLegIDs) {
				t.Fatalf("closure %s joined %d legs, expected %d", closure.CallID, len(complete.Legs), len(closure.ExpectedBLegIDs))
			}
		}

		var hiddenCall usageevidence.BillingCallID
		for _, closure := range closures {
			if len(closure.ExpectedBLegIDs) == 2 {
				if hiddenCall != "" {
					t.Fatalf("more than one two-leg root call: %s and %s", hiddenCall, closure.CallID)
				}
				hiddenCall = closure.CallID
			}
		}
		if hiddenCall == "" {
			t.Fatal("the hidden thinker turn produced no two-leg root call")
		}
		bf105ClosureForCall(t, closures, hiddenCall)

		hiddenLegs := bf105LegsForCall(legs, hiddenCall)
		if len(hiddenLegs) != 2 {
			t.Fatalf("hidden turn legs = %d, want thinker + executor", len(hiddenLegs))
		}
		surfaced := 0
		var thinker, executor *usageevidence.CallLegUsageRecord
		for i := range hiddenLegs {
			leg := hiddenLegs[i]
			if leg.Surfaced == usageevidence.SurfacedYes {
				surfaced++
			}
			switch leg.BackendID {
			case "thinker-be":
				thinker = &hiddenLegs[i]
			case "exec-be":
				executor = &hiddenLegs[i]
			}
		}
		if surfaced != 1 {
			t.Fatalf("client-surfaced legs on the hidden turn = %d, want exactly one", surfaced)
		}
		if thinker == nil || executor == nil {
			t.Fatalf("hidden turn attribution = thinker %v, executor %v; want one leg from each backend", thinker != nil, executor != nil)
		}
		if thinker.Surfaced != usageevidence.SurfacedNo {
			t.Fatalf("hidden thinker leg surfaced = %q, want %q", thinker.Surfaced, usageevidence.SurfacedNo)
		}
		if thinker.Outcome != usageevidence.LegOutcomeWinner {
			t.Fatalf("hidden thinker leg outcome = %q, want a normal completed winner", thinker.Outcome)
		}
		if executor.Surfaced != usageevidence.SurfacedYes {
			t.Fatalf("visible executor leg surfaced = %q, want %q", executor.Surfaced, usageevidence.SurfacedYes)
		}
		// Both legs are attributable: each row exists with its own identity.
		if thinker.BLegID == "" || executor.BLegID == "" || thinker.BLegID == executor.BLegID {
			t.Fatalf("attributable B-leg identities = thinker %q, executor %q", thinker.BLegID, executor.BLegID)
		}
	})

	t.Run("visible", func(t *testing.T) {
		ex := TestExecutor()
		ex.Store, _ = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
		ex.Bus = hooks.New(hooks.Config{})
		ex.Backends = map[string]execbackend.Backend{
			"be": {
				Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
				Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					return testExecutorTextStream("served answer"), nil
				},
			},
		}
		ledger := &bf105Ledger{}
		bf105WireBilling(ex, ledger)

		bf105ServeCall(t, ex, &aipapi.Call{
			Session:  aipapi.SessionRef{AuthoritativeSessionID: "sess-bf105-visible", ContinuityKey: "sess-bf105-visible"},
			Route:    aipapi.RouteIntent{Selector: "be:m"},
			Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
		})

		closures, legs := ledger.snapshot()
		if len(closures) != 1 {
			t.Fatalf("root closures = %d, want exactly one", len(closures))
		}
		if len(legs) != 1 {
			t.Fatalf("terminal leg rows = %d, want the one client-delivered leg", len(legs))
		}
		if legs[0].Outcome != usageevidence.LegOutcomeWinner {
			t.Fatalf("client-delivered leg outcome = %q, want winner", legs[0].Outcome)
		}
		if legs[0].Surfaced != usageevidence.SurfacedYes {
			t.Fatalf("client-delivered leg surfaced = %q, want %q", legs[0].Surfaced, usageevidence.SurfacedYes)
		}
		if _, err := usageevidence.JoinCompleteCall(closures[0], legs); err != nil {
			t.Fatalf("client-delivered root closure is not complete: %v", err)
		}
	})
}
