package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
)

func bf402pHandle() billingport.AttemptExposureHandle {
	return billingport.AttemptExposureHandle{StoreID: "store-bf402p", BillingCallID: "call-bf402p", ExposureID: "exposure-bf402p-7d31", QuoteID: "quote-9c41f2-opaque"}
}

func TestFinancialSafetyBF402P_Runtime(t *testing.T) {
	t.Run("stamp_preserves_handle", func(t *testing.T) {
		handle, state := bf402pHandle(), newBillingCallState("call-bf402p")
		prep := &preparedRequest{billingCallID: "call-bf402p", billingCallState: state}
		e := &Executor{}
		e.stampExposureIdentity(context.Background(), prep, billingport.CallExposure{AccountID: "acct-bf402p", AttemptExposure: handle}, billingport.CallExposure{AccountID: "acct-fallback"})
		prep.ensureRecvTurnFacts(context.Background())
		if prep.recvTurnFacts.billingCallState != state {
			t.Fatal("recvTurnFacts replaced the request billing state")
		}
		e.stampExposureIdentity(context.Background(), prep, billingport.CallExposure{AccountID: "acct-later"}, billingport.CallExposure{AccountID: "acct-other"})
		if got, ok := state.attemptExposureHandle(); !ok || got != handle {
			t.Fatalf("frozen handle = %+v/%v, want %+v", got, ok, handle)
		}
	})

	t.Run("freeze_nonoverwrite", func(t *testing.T) {
		want := bf402pHandle()
		partial, blank, invalid := want, want, want
		partial.QuoteID = ""
		blank.ExposureID = " "
		invalid.QuoteID = "\xff"
		state := newBillingCallState("call-bf402p")
		for _, malformed := range []billingport.AttemptExposureHandle{{}, partial, blank, invalid} {
			state.freezeAttemptExposure(malformed)
		}
		if _, ok := state.attemptExposureHandle(); ok {
			t.Fatal("malformed handle set presence")
		}
		state.freezeAttemptExposure(want)
		later := want
		later.ExposureID = "exposure-later"
		state.freezeAttemptExposure(later)
		state.freezeAttemptExposure(invalid)
		if got, ok := state.attemptExposureHandle(); !ok || got != want {
			t.Fatalf("handle = %+v/%v, want the first complete %+v", got, ok, want)
		}
		var nilState *billingCallState
		nilState.freezeAttemptExposure(want)
		if _, ok := nilState.attemptExposureHandle(); ok {
			t.Fatal("nil state must stay absent")
		}
	})

	t.Run("replacement_continuity", func(t *testing.T) {
		handle := bf402pHandle()
		state := newBillingCallState("call-bf402p")
		state.freezeAttemptExposure(handle)
		facts := recvTurnFacts{billingCallID: "call-bf402p", billingCallState: state}
		var pinned []*billingCallState
		r := &recoveryController{opener: func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
			pinned = append(pinned, req.pinnedFacts.billingCallState)
			return replacementOpenResult{}, nil
		}}
		if _, err := r.openReplacement(context.Background(), facts.terminalFacts(), nil, false); err != nil {
			t.Fatalf("openReplacement: %v", err)
		}
		if _, err := r.openInterleavedAttempt(context.Background(), facts, interleavedstate.State{}); err != nil {
			t.Fatalf("openInterleavedAttempt: %v", err)
		}
		if len(pinned) != 2 {
			t.Fatalf("replacement openers = %d, want 2", len(pinned))
		}
		for i, pinnedState := range pinned {
			if pinnedState != state {
				t.Fatalf("opener %d pinned state = %p, want the request state %p", i, pinnedState, state)
			}
			if got, ok := pinnedState.attemptExposureHandle(); !ok || got != handle {
				t.Fatalf("opener %d handle = %+v/%v, want %+v", i, got, ok, handle)
			}
		}
		state.freezeAttemptExposure(billingport.AttemptExposureHandle{StoreID: "store-bf402p", BillingCallID: "call-bf402p", ExposureID: "exposure-other", QuoteID: "quote-other"})
		if got, _ := state.attemptExposureHandle(); got != handle {
			t.Fatalf("replacement overwrote the frozen handle: %+v", got)
		}
	})
}
