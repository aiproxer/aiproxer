package snapshotgen_test

// Cancellation can land while a caller's admission is inside the operator's
// concurrency store. The limiter reserves the slot before that call and commits
// it after the store answers, so a cancellation observed only by the caller
// leaves the generation's capacity committed until the caller releases the
// lease or the lease expires. That is a real limitation, not a defect to hide:
// operations documentation states capacity can be held for up to one lease TTL
// after a cancellation burst. This test pins the behaviour so a future change
// makes the choice explicit instead of silently altering the bound.

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

func TestMaxActiveLimiter_CancelDuringStoreAdmissionHoldsSlotUntilRelease(t *testing.T) {
	t.Parallel()

	admitStarted := make(chan struct{}, 1)
	admitGate := make(chan struct{})
	inner := &gatedConcurrency{admitStarted: admitStarted, admitGate: admitGate}
	limiter := generationLimiter(t, 1, inner)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		decision authority.LeaseDecision
		err      error
	}
	admitted := make(chan outcome, 1)
	go func() {
		decision, err := limiter.AdmitLease(ctx, leaseAdmission("canceled-in-store"))
		admitted <- outcome{decision: decision, err: err}
	}()

	select {
	case <-admitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("admission never reached the store")
	}
	cancel()

	// The slot is already reserved, and the canceled caller cannot give it back
	// while it is still inside the store: an unrelated admission of the same
	// generation is refused, not queued.
	blocked, err := limiter.AdmitLease(context.Background(), leaseAdmission("unrelated"))
	if err != nil {
		t.Fatalf("unrelated admission error = %v, want a decision", err)
	}
	if blocked.Kind != authority.LeaseDeny {
		t.Fatalf("unrelated admission kind = %q, want deny while the canceled caller holds the only slot", blocked.Kind)
	}

	close(admitGate)
	var first outcome
	select {
	case first = <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight admission never returned after the store answered")
	}
	// The store answers allow and the limiter commits it: the cancellation is
	// not observed after the store call, so the caller receives an allow it must
	// release. Nothing is silently dropped; the lease is its to release.
	if first.err != nil {
		t.Fatalf("in-flight admission error = %v, want nil: the store answered allow", first.err)
	}
	if first.decision.Kind != authority.LeaseAllow || first.decision.LeaseID == "" {
		t.Fatalf("in-flight admission = %+v, want an allow carrying the store lease id", first.decision)
	}

	if err := limiter.ReleaseLease(context.Background(), authority.LeaseRelease{
		RequestID: "canceled-in-store", LeaseID: first.decision.LeaseID, Reason: "caller released",
	}); err != nil {
		t.Fatalf("release: %v", err)
	}
	next, err := limiter.AdmitLease(context.Background(), leaseAdmission("after-release"))
	if err != nil {
		t.Fatalf("admission after release: %v", err)
	}
	if next.Kind != authority.LeaseAllow {
		t.Fatalf("admission after release kind = %q, want allow: capacity must return once the lease is released", next.Kind)
	}
}
