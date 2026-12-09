package snapshotgen_test

// Generation max-active admission runs on the request path of every served
// attempt, and its provider calls are I/O to the operator's concurrency store.
// The limiter's mutex is the generation's admission budget, so holding it
// across provider I/O serializes an entire generation behind one store call,
// and an admission that never consults its own context acquires capacity the
// caller already abandoned.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/runtimegen"
)

// gatedConcurrency is an inner concurrency store whose admit and release calls
// park on test gates. Nothing but the limiter is under test: the store grants
// every admission and answers every release without an opinion.
type gatedConcurrency struct {
	mu sync.Mutex

	leaseCount uint64

	admitStarted chan struct{}
	admitGate    <-chan struct{}
	releaseStart chan struct{}
	releaseGate  <-chan struct{}
}

func (g *gatedConcurrency) AdmitLease(_ context.Context, _ authority.LeaseAdmission) (authority.LeaseDecision, error) {
	g.mu.Lock()
	g.leaseCount++
	n := g.leaseCount
	g.mu.Unlock()
	if g.admitStarted != nil {
		select {
		case g.admitStarted <- struct{}{}:
		default:
		}
	}
	if g.admitGate != nil {
		<-g.admitGate
	}
	return authority.LeaseDecision{
		Kind:            authority.LeaseAllow,
		LeaseID:         fmt.Sprintf("store-lease-%d", n),
		Generation:      1,
		ExpiresAt:       time.Now().UTC().Add(time.Minute),
		RemainingSlots:  0,
		RenewBefore:     20 * time.Second,
		TTL:             time.Minute,
		FailureBehavior: authority.FailureFailClosed,
	}, nil
}

func (g *gatedConcurrency) RenewLease(context.Context, authority.LeaseRenew) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{Kind: authority.LeaseDeny}, nil
}

func (g *gatedConcurrency) ReleaseLease(context.Context, authority.LeaseRelease) error {
	if g.releaseStart != nil {
		select {
		case g.releaseStart <- struct{}{}:
		default:
		}
	}
	if g.releaseGate != nil {
		<-g.releaseGate
	}
	return nil
}

func (g *gatedConcurrency) QueryLeases(context.Context, authority.LeaseQuery) (authority.LeasePage, error) {
	return authority.LeasePage{}, nil
}

func (g *gatedConcurrency) admitted() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.leaseCount
}

// generationLimiter compiles one executable generation whose request
// coordinator enforces maxActive through the limiter over inner.
func generationLimiter(t *testing.T, maxActive int, inner authority.ConcurrencyProvider) authority.ConcurrencyProvider {
	t.Helper()
	return generationCoordinator(t, maxActive, inner).Concurrency
}

func generationCoordinator(t *testing.T, maxActive int, inner authority.ConcurrencyProvider) *authoritycoord.RequestCoordinator {
	t.Helper()
	exec, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID:                "static",
		Version:                 "max-active-limiter-slice",
		State:                   economics.SnapshotReady,
		ConcurrencyRegistration: concReg("conc", inner),
		MaxActiveRequests:       maxActive,
	})
	if err != nil {
		t.Fatalf("compile executable: %v", err)
	}
	if exec.RequestCoord == nil || exec.RequestCoord.Concurrency == nil {
		t.Fatal("compiled generation must own a live request coordinator concurrency object")
	}
	return exec.RequestCoord
}

func leaseAdmission(requestID string) authority.LeaseAdmission {
	return authority.LeaseAdmission{RequestID: requestID, TTL: time.Minute}
}

// TestMaxActiveLimiter_AdmissionIsNotSerializedBehindProviderRelease proves one
// generation's admissions never queue behind another request's release I/O.
//
// The release is the compensation path of a finished request, and the inner
// store's release can take as long as its own bound allows. When the limiter
// keeps its mutex across that call, every unrelated admission of the same
// generation waits for it even though the admission's own context and budget
// are live, so one slow release throttles the generation. Admission must
// reserve its place in the limiter's own budget, drop the mutex, and let the
// store call run.
func TestMaxActiveLimiter_AdmissionIsNotSerializedBehindProviderRelease(t *testing.T) {
	t.Parallel()

	releaseStart := make(chan struct{}, 1)
	releaseGate := make(chan struct{})
	var releaseOnce sync.Once
	openRelease := func() { releaseOnce.Do(func() { close(releaseGate) }) }
	t.Cleanup(openRelease)

	inner := &gatedConcurrency{releaseStart: releaseStart, releaseGate: releaseGate}
	limiter := generationLimiter(t, 2, inner)

	first, err := limiter.AdmitLease(context.Background(), leaseAdmission("hold-release"))
	if err != nil {
		t.Fatalf("first admission: %v", err)
	}
	if first.Kind != authority.LeaseAllow {
		t.Fatalf("first admission kind = %q, want allow", first.Kind)
	}

	releaseDone := make(chan error, 1)
	go func() {
		releaseDone <- limiter.ReleaseLease(context.Background(), authority.LeaseRelease{
			LeaseID:   first.LeaseID,
			RequestID: "hold-release",
		})
	}()
	select {
	case <-releaseStart:
	case <-time.After(2 * time.Second):
		t.Fatal("inner release was never invoked")
	}

	type admitOutcome struct {
		decision authority.LeaseDecision
		err      error
	}
	admitted := make(chan admitOutcome, 1)
	go func() {
		decision, err := limiter.AdmitLease(context.Background(), leaseAdmission("concurrent"))
		admitted <- admitOutcome{decision: decision, err: err}
	}()

	select {
	case got := <-admitted:
		if got.err != nil {
			t.Fatalf("concurrent admission: %v", got.err)
		}
		if got.decision.Kind != authority.LeaseAllow {
			t.Fatalf("concurrent admission kind = %q, want allow", got.decision.Kind)
		}
	case <-time.After(2 * time.Second):
		openRelease()
		<-releaseDone
		t.Fatal("admission blocked behind a provider release; the limiter mutex is held across the inner call")
	}

	openRelease()
	if err := <-releaseDone; err != nil {
		t.Fatalf("release: %v", err)
	}
}

// TestMaxActiveLimiter_PendingAdmissionHoldsItsBudgetSlot proves the limiter
// keeps enforcing maxActive while an admission is inside the store.
//
// The limit is the generation's admission budget. A store call that has
// returned allow has already taken capacity, so the slot must be reserved for
// the whole store call: with one slot, the second request is denied at once
// instead of waiting for the first store call and then being admitted over
// the limit.
func TestMaxActiveLimiter_PendingAdmissionHoldsItsBudgetSlot(t *testing.T) {
	t.Parallel()

	admitStart := make(chan struct{}, 1)
	admitGate := make(chan struct{})
	var gateOnce sync.Once
	openAdmit := func() { gateOnce.Do(func() { close(admitGate) }) }
	t.Cleanup(openAdmit)

	inner := &gatedConcurrency{admitStarted: admitStart, admitGate: admitGate}
	limiter := generationLimiter(t, 1, inner)

	inFlight := make(chan error, 1)
	go func() {
		_, err := limiter.AdmitLease(context.Background(), leaseAdmission("in-flight"))
		inFlight <- err
	}()
	select {
	case <-admitStart:
	case <-time.After(2 * time.Second):
		t.Fatal("inner admission was never invoked")
	}

	type admitOutcome struct {
		decision authority.LeaseDecision
		err      error
	}
	overflow := make(chan admitOutcome, 1)
	go func() {
		decision, err := limiter.AdmitLease(context.Background(), leaseAdmission("overflow"))
		overflow <- admitOutcome{decision: decision, err: err}
	}()

	select {
	case got := <-overflow:
		if got.err != nil {
			t.Fatalf("overflow admission error: %v", got.err)
		}
		if got.decision.Kind != authority.LeaseDeny {
			t.Fatalf("overflow admission kind = %q, want deny while the only slot is in flight", got.decision.Kind)
		}
	case <-time.After(2 * time.Second):
		openAdmit()
		<-inFlight
		t.Fatal("overflow admission blocked behind the in-flight store call instead of being denied")
	}

	openAdmit()
	if err := <-inFlight; err != nil {
		t.Fatalf("in-flight admission: %v", err)
	}
	if got := inner.admitted(); got != 1 {
		t.Fatalf("inner admissions = %d, want 1: the overflow request must not reach the store", got)
	}
}

// TestMaxActiveLimiter_CanceledAdmissionAcquiresNothing proves a canceled
// caller never takes a slot.
//
// Admission is the first capacity decision of a request. A caller whose
// context is already canceled cannot use the capacity, and acquiring it anyway
// leaks a slot that only a later release would return. The limiter must
// observe the caller's cancellation before it consults the store.
func TestMaxActiveLimiter_CanceledAdmissionAcquiresNothing(t *testing.T) {
	t.Parallel()

	inner := &gatedConcurrency{}
	limiter := generationLimiter(t, 1, inner)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := limiter.AdmitLease(ctx, leaseAdmission("canceled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled admission error = %v, want context.Canceled", err)
	}
	if got := inner.admitted(); got != 0 {
		t.Fatalf("inner admissions = %d, want 0: a canceled admission must not reach the store", got)
	}

	live, err := limiter.AdmitLease(context.Background(), leaseAdmission("live"))
	if err != nil {
		t.Fatalf("live admission after a canceled one: %v", err)
	}
	if live.Kind != authority.LeaseAllow {
		t.Fatalf("live admission kind = %q, want allow", live.Kind)
	}
}
