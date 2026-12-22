package authoritycoord

import (
	"errors"
	"testing"
)

// A caller that joins an in-flight settlement must receive that attempt's own
// failure even when the next retry starts before the waiter consumes the
// result. Reading shared tracker state at wakeup would observe the replacement
// attempt instead of the failure that woke the waiter.
func TestSettlementTracker_WaiterReceivesAttemptFailureAcrossImmediateRetry(t *testing.T) {
	tracker := newSettlementTracker()

	skip, wait, finish := tracker.beginSettle("p")
	if skip || wait != nil || finish == nil {
		t.Fatalf("first beginSettle = (skip=%v, wait=%v, finish=%v), want owner", skip, wait != nil, finish == nil)
	}

	skip, waiter, waiterFinish := tracker.beginSettle("p")
	if skip || waiter == nil || waiterFinish != nil {
		t.Fatalf("second beginSettle = (skip=%v, wait=%v, finish=%v), want in-flight waiter", skip, waiter == nil, waiterFinish != nil)
	}

	wantErr := errors.New("transient settle failure")
	finish(wantErr)

	// Start the retry before consuming the waiter result.
	skip, retryWait, retryFinish := tracker.beginSettle("p")
	if skip || retryWait != nil || retryFinish == nil {
		t.Fatalf("retry beginSettle = (skip=%v, wait=%v, finish=%v), want new owner", skip, retryWait != nil, retryFinish == nil)
	}

	select {
	case got := <-waiter:
		if !errors.Is(got, wantErr) {
			t.Fatalf("waiter error = %v, want %v", got, wantErr)
		}
	default:
		t.Fatal("waiter result was not delivered before retry started")
	}

	retryFinish(nil)
	skip, wait, finish = tracker.beginSettle("p")
	if !skip || wait != nil || finish != nil {
		t.Fatalf("post-success beginSettle = (skip=%v, wait=%v, finish=%v), want skip", skip, wait != nil, finish == nil)
	}
}
