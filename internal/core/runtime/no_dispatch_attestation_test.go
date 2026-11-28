package runtime

// D1a proves the call-scoped dispatch counter and the attestation that ride every
// closure. The rows drive the real executor through the existing bf402 rig, so
// they cross the production openAttemptTx/abort-closure boundary rather than a
// private helper:
//
//	declaration_refusal        the runtime refuses before the adapter is entered;
//	                           it must count zero dispatches.
//	declared_unconforming      the adapter declares v1, is entered and really
//	                           dispatches (opens=1); it must count a dispatch.
//	bare_prepared_refusal      the adapter refuses with the ordinary
//	                           prepared-send error; it is a refusal, not a proof,
//	                           so the attempt stays counted.
//
// Absence of a positive adapter proof is never a no-dispatch fact, which is why
// the second and third rows stay held.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// newD1ARig builds one real executor with a capture sink and the bf402
// attempt-control double, which satisfies the FS1 armed precondition without
// evaluating money.
func newD1ARig(t *testing.T) *bf402Rig {
	t.Helper()
	return newBF402Rig(t, &bf402Control{})
}

// d1aSealOne returns the single closure the runtime appended.
func d1aSealOne(t *testing.T, rig *bf402Rig) usageevidence.CallUsageRecord {
	t.Helper()
	rig.sink.mu.Lock()
	calls := append([]usageevidence.CallUsageRecord(nil), rig.sink.calls...)
	rig.sink.mu.Unlock()
	require.Len(t, calls, 1, "the refusal still writes exactly one call closure")
	return calls[0]
}

// TestD1A_CounterCountsDispatchesByDefault pins the counter semantics on the
// call-scoped state itself, including the fail-safe defaults a future caller
// could otherwise break.
func TestD1A_CounterCountsDispatchesByDefault(t *testing.T) {
	t.Parallel()

	callID := usageevidence.BillingCallID("bc_" + strings.Repeat("c", 32))

	for _, tc := range []struct {
		name       string
		enter      int
		prove      int
		attempts   int
		dispatches int
	}{
		{"untouched_call_attests_zero_of_zero", 0, 0, 0, 0},
		{"entry_without_proof_stays_a_dispatch", 1, 0, 1, 1},
		{"proof_only_subtracts_its_own_entry", 1, 1, 1, 0},
		{"proof_without_entry_never_invents_zero", 0, 1, 0, 0},
		{"second_entry_is_not_hidden_by_one_proof", 2, 1, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newBillingCallState(callID)
			for i := 0; i < tc.enter; i++ {
				state.noteDispatchAttempt()
			}
			for i := 0; i < tc.prove; i++ {
				state.noteNonDispatch()
			}
			attempts, dispatches := state.freezeDispatchCounts()
			if attempts != tc.attempts || dispatches != tc.dispatches {
				t.Fatalf("counts = %d/%d, want %d/%d", attempts, dispatches, tc.attempts, tc.dispatches)
			}
		})
	}

	t.Run("counts_freeze_once", func(t *testing.T) {
		state := newBillingCallState(callID)
		state.noteDispatchAttempt()
		state.freezeAllocatedBLegs() // freezes the call observation
		state.noteDispatchAttempt()
		state.noteNonDispatch()
		attempts, dispatches := state.freezeDispatchCounts()
		if attempts != 1 || dispatches != 1 {
			t.Fatalf("post-freeze accounting moved = %d/%d, want the frozen 1/1", attempts, dispatches)
		}
	})
}

// TestD1A_AttestationThroughRealExecutor proves the sealed attestation agrees
// with what the adapter actually did.
func TestD1A_AttestationThroughRealExecutor(t *testing.T) {
	t.Parallel()

	t.Run("declaration_refusal_counts_zero_dispatches", func(t *testing.T) {
		rig := newD1ARig(t)
		opens := 0
		rig.ex.Backends = map[string]execbackend.Backend{
			bf402BackendID: d1aUndeclaredBackend(&opens),
		}
		require.Error(t, d1aExecute(rig))
		require.Zero(t, opens, "an undeclared backend must never be entered")

		record := d1aSealOne(t, rig)
		require.NotNil(t, record.DispatchAttestation, "the closure writer must seal an attestation")
		if record.DispatchAttestation.Attempts != 0 || record.DispatchAttestation.Dispatches != 0 {
			t.Fatalf("declaration refusal attested %d/%d, want 0/0",
				record.DispatchAttestation.Attempts, record.DispatchAttestation.Dispatches)
		}
	})

	t.Run("declared_unconforming_counts_a_dispatch", func(t *testing.T) {
		rig := newD1ARig(t)
		opens := 0
		rig.ex.Backends = map[string]execbackend.Backend{
			bf402BackendID: d1aDispatchingBackend(&opens),
		}
		require.Error(t, d1aExecute(rig))
		require.Equal(t, 1, opens, "the non-conforming adapter really dispatched")

		record := d1aSealOne(t, rig)
		require.NotNil(t, record.DispatchAttestation)
		if record.DispatchAttestation.Attempts != 1 || record.DispatchAttestation.Dispatches != 1 {
			t.Fatalf("a dispatching adapter attested %d/%d, want 1/1",
				record.DispatchAttestation.Attempts, record.DispatchAttestation.Dispatches)
		}
	})

	t.Run("bare_prepared_refusal_stays_counted", func(t *testing.T) {
		rig := newD1ARig(t)
		opens := 0
		rig.ex.Backends = map[string]execbackend.Backend{
			bf402BackendID: d1aPlainRefusingBackend(&opens),
		}
		err := d1aExecute(rig)
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.NotErrorIs(t, err, billing.ErrPreparedSendNotDispatched,
			"the runtime must never synthesize the adapter's proof")

		record := d1aSealOne(t, rig)
		require.NotNil(t, record.DispatchAttestation)
		if record.DispatchAttestation.Dispatches != 1 {
			t.Fatalf("a bare prepared-send refusal attested %d dispatches, want it held at 1",
				record.DispatchAttestation.Dispatches)
		}
	})
}

// d1aExecute drives one canonical turn through the rig's executor.
func d1aExecute(rig *bf402Rig) error {
	return rig.execute(bf402PrincipalContext())
}

// d1aUndeclaredBackend never declares prepared-send accounting v1 and never
// dispatches.
func d1aUndeclaredBackend(opens *int) execbackend.Backend {
	return execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
			Operation: aipapi.OperationOpenAIChatCompletions,
			Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
		}),
		EnforcesMaxOutputTokens: true,
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			*opens++
			return nil, errors.New("probe: an undeclared backend must never be entered")
		},
	}
}

// d1aDispatchingBackend declares prepared-send accounting v1, is entered, and
// performs a provider send without ever calling the prepared-send callback.
func d1aDispatchingBackend(opens *int) execbackend.Backend {
	return execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
			Operation: aipapi.OperationOpenAIChatCompletions,
			Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
		}),
		EnforcesMaxOutputTokens:       true,
		PreparedSendAccountingVersion: execbackend.PreparedSendAccountingVersionV1,
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			*opens++
			return nil, errors.New("probe: dispatched without the prepared-send callback")
		},
	}
}

// d1aPlainRefusingBackend declares v1 and refuses with the ordinary
// prepared-send error: a refusal the attestation must NOT treat as a proof.
func d1aPlainRefusingBackend(opens *int) execbackend.Backend {
	be := d1aDispatchingBackend(opens)
	be.Open = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		return nil, billing.ErrPreparedSendRefused
	}
	return be
}
