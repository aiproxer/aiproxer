package app_test

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"go.uber.org/goleak"
)

// controllableAmbiguousStore drives deterministic reconciler scenarios.
type controllableAmbiguousStore struct {
	mu sync.Mutex

	appendFn  func(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error)
	lookupFn  func(context.Context, string) (terminalwork.WorkRecord, bool, error)
	promoteFn func(context.Context, terminalwork.PromotePendingCommand) error

	inner *workstore.MemoryStore

	appendCalls  atomic.Int32
	lookupCalls  atomic.Int32
	promoteCalls atomic.Int32
}

func (s *controllableAmbiguousStore) AppendIntentOutcome(ctx context.Context, rec terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
	s.appendCalls.Add(1)
	s.mu.Lock()
	fn := s.appendFn
	inner := s.inner
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, rec)
	}
	if inner != nil {
		return inner.AppendIntentOutcome(ctx, rec)
	}
	return terminalwork.AppendIntentOutcome{}, errors.New("append unavailable")
}

func (s *controllableAmbiguousStore) LookupIntent(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
	s.lookupCalls.Add(1)
	s.mu.Lock()
	fn := s.lookupFn
	inner := s.inner
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, workID)
	}
	if inner != nil {
		return inner.LookupIntent(ctx, workID)
	}
	return terminalwork.WorkRecord{}, false, errors.New("lookup unavailable")
}

func (s *controllableAmbiguousStore) PromotePending(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
	s.promoteCalls.Add(1)
	s.mu.Lock()
	fn := s.promoteFn
	inner := s.inner
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, cmd)
	}
	if inner != nil {
		return inner.PromotePending(ctx, cmd)
	}
	return errors.New("promote unavailable")
}

func (s *controllableAmbiguousStore) setAppend(fn func(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error)) {
	s.mu.Lock()
	s.appendFn = fn
	s.mu.Unlock()
}

func (s *controllableAmbiguousStore) setLookup(fn func(context.Context, string) (terminalwork.WorkRecord, bool, error)) {
	s.mu.Lock()
	s.lookupFn = fn
	s.mu.Unlock()
}

func (s *controllableAmbiguousStore) setPromote(fn func(context.Context, terminalwork.PromotePendingCommand) error) {
	s.mu.Lock()
	s.promoteFn = fn
	s.mu.Unlock()
}

func newTestReconciler(t *testing.T, store app.AmbiguousAppendStore, pins *app.GenerationPinTracker, cfg app.AmbiguousAppendReconcilerConfig) *app.AmbiguousAppendReconciler {
	t.Helper()
	cfg.Pins = pins
	if cfg.RetryMin == 0 && cfg.RetryMax == 0 && cfg.After == nil {
		cfg.RetryMin = time.Millisecond
		cfg.RetryMax = 5 * time.Millisecond
		cfg.After = func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				d = time.Millisecond
			}
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	if cfg.OperationLimit <= 0 {
		cfg.OperationLimit = time.Second
	}
	r, err := app.NewAmbiguousAppendReconciler(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = r.Shutdown(ctx)
	})
	return r
}

func waitPending(t *testing.T, r *app.AmbiguousAppendReconciler, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.Pending() == want {
			return
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("pending=%d want %d", r.Pending(), want)
}

func waitTrackerLen(t *testing.T, pins *app.GenerationPinTracker, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pins.Len() == want {
			return
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("tracker len=%d want %d", pins.Len(), want)
}

func sampleRecord(workID string) terminalwork.WorkRecord {
	return terminalwork.WorkRecord{
		WorkID:         workID,
		SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: "sk_" + workID},
		PayloadVersion: 1,
		Kind:           sdk.WorkKindSettleRequestProvider,
		State:          sdk.WorkStateIntent,
		ProviderID:     "quota",
		Versions:       terminalwork.BoundVersions{GenerationID: "1", ProviderID: "quota"},
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
}

func TestAmbiguousAppend_CommitAmbiguousLookupMissThenReplay(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "amb-replay"})
	if err != nil {
		t.Fatal(err)
	}
	rec := sampleRecord("tw_amb_replay")
	if _, err := backing.AppendIntentOutcome(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	var appendN atomic.Int32
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		n := appendN.Add(1)
		if n == 1 {
			return terminalwork.AppendIntentOutcome{}, errors.New("transport ambiguous")
		}
		return backing.AppendIntentOutcome(ctx, r)
	})
	var lookupN atomic.Int32
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		n := lookupN.Add(1)
		if n == 1 {
			return terminalwork.WorkRecord{}, false, nil // immediate miss races commit
		}
		return backing.LookupIntent(ctx, workID)
	})

	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 8})
	pin := &countingPin{}
	if err := r.Take(context.Background(), app.AmbiguousAppend{
		WorkID: rec.WorkID, Record: rec, Pin: pin, Cause: errors.New("ambiguous"),
	}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)
	if pin.releases.Load() != 0 {
		t.Fatalf("pin released early: %d", pin.releases.Load())
	}
}

func TestAmbiguousAppend_NeverCommitsThenRecoversInsert(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "amb-recover"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	var fail atomic.Bool
	fail.Store(true)
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		if fail.Load() {
			return terminalwork.AppendIntentOutcome{}, errors.New("db down")
		}
		return backing.AppendIntentOutcome(ctx, r)
	})
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		if fail.Load() {
			return terminalwork.WorkRecord{}, false, errors.New("lookup down")
		}
		return backing.LookupIntent(ctx, workID)
	})

	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 8})
	pin := &countingPin{}
	rec := sampleRecord("tw_amb_recover")
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, r, 1)
	if pins.Len() != 0 || pin.releases.Load() != 0 {
		t.Fatalf("must retain candidate while failing; pins=%d releases=%d", pins.Len(), pin.releases.Load())
	}
	fail.Store(false)
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)
	if pin.releases.Load() != 0 {
		t.Fatalf("pin released=%d", pin.releases.Load())
	}
	_, found, err := backing.LookupIntent(context.Background(), rec.WorkID)
	if err != nil || !found {
		t.Fatalf("expected durable row after recovery; found=%v err=%v", found, err)
	}
}

func TestAmbiguousAppend_IntentServiceNotFoundStillHandsOff(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "handoff-miss"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	var fail atomic.Bool
	fail.Store(true)
	store.setAppend(func(ctx context.Context, rec terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		if fail.Load() {
			return terminalwork.AppendIntentOutcome{}, errors.New("ambiguous transport")
		}
		return backing.AppendIntentOutcome(ctx, rec)
	})
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		if fail.Load() {
			return terminalwork.WorkRecord{}, false, nil
		}
		return backing.LookupIntent(ctx, workID)
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	svc := app.NewIntentService(intentStoreAdapter{store}, app.IntentServiceConfig{
		Pins:             pins,
		AmbiguousHandoff: r,
	})
	pin := &countingPin{}
	ctx := genpin.WithRetainer(context.Background(), &staticRetainer{inst: "i", id: "1", pin: pin})
	err = svc.AcceptSettleFailure(ctx, settleInput("req-miss-hand", "a"))
	if err == nil || !errors.Is(err, app.ErrDurablePending) {
		t.Fatalf("got %v want ErrDurablePending", err)
	}
	waitPending(t, r, 1)
	if pin.releases.Load() != 0 {
		t.Fatalf("pin must survive handoff; releases=%d", pin.releases.Load())
	}
	fail.Store(false)
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)
}

type intentStoreAdapter struct{ *controllableAmbiguousStore }

func (a intentStoreAdapter) AppendIntent(ctx context.Context, rec terminalwork.WorkRecord) error {
	_, err := a.AppendIntentOutcome(ctx, rec)
	return err
}

func TestAmbiguousAppend_AppendAndLookupPanicsPreservePin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "panic-handoff"})
		if err != nil {
			t.Fatal(err)
		}
		store := &controllableAmbiguousStore{inner: backing}
		finishAppend := make(chan struct{})
		resumeAppend := sync.OnceFunc(func() { close(finishAppend) })
		defer resumeAppend()
		store.setAppend(func(ctx context.Context, rec terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
			if store.appendCalls.Load() == 1 {
				if _, err := backing.AppendIntentOutcome(ctx, rec); err != nil {
					return terminalwork.AppendIntentOutcome{}, err
				}
				<-finishAppend
			}
			if store.appendCalls.Load() <= 2 {
				panic("append interrupted")
			}
			return backing.AppendIntentOutcome(ctx, rec)
		})
		store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
			if store.lookupCalls.Load() <= 2 {
				panic("lookup interrupted")
			}
			return backing.LookupIntent(ctx, workID)
		})
		promoted := make(chan error, 1)
		store.setPromote(func(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
			err := backing.PromotePending(ctx, cmd)
			promoted <- err
			return err
		})

		pins := app.NewGenerationPinTracker()
		reconciler := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 1})
		pin := &countingPin{}
		ctx := genpin.WithRetainer(t.Context(), &staticRetainer{inst: "inst-a", id: "7", pin: pin})
		svc := app.NewIntentService(intentStoreAdapter{store}, app.IntentServiceConfig{Pins: pins, AmbiguousHandoff: reconciler})
		accepted := make(chan error, 1)
		go func() {
			_, err := svc.TryAcceptLeaseSetReleaseWithOwnership(ctx, app.LeaseSetReleaseInput{RequestID: "req-panic-handoff", LeaseSetID: "set-1"})
			accepted <- err
		}()
		synctest.Wait()
		shutdown := make(chan error, 1)
		go func() { shutdown <- reconciler.Shutdown(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-shutdown:
			t.Fatalf("shutdown missed the in-flight reserved append: %v", err)
		default:
		}
		resumeAppend()
		if err := <-accepted; !errors.Is(err, app.ErrDurablePending) {
			t.Fatalf("ambiguous append did not transfer ownership during shutdown: %v", err)
		}

		synctest.Wait()
		if pending, releases := reconciler.Pending(), pin.releases.Load(); pending != 1 || releases != 0 {
			t.Fatalf("worker lost pin after retry panic: pending=%d releases=%d", pending, releases)
		}
		select {
		case err := <-promoted:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("reconciler did not retry and promote the intent")
		}
		if err := <-shutdown; err != nil {
			t.Fatal(err)
		}
		if pins.Len() != 1 || reconciler.Pending() != 0 || pin.releases.Load() != 0 {
			t.Fatalf("reconciled pin ownership is inconsistent: tracked=%d pending=%d releases=%d", pins.Len(), reconciler.Pending(), pin.releases.Load())
		}
	})
}

func TestAmbiguousAppend_RequestCancelAfterHandoffContinues(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "cancel-after"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	gate := make(chan struct{})
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		<-gate
		return backing.AppendIntentOutcome(ctx, r)
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	pin := &countingPin{}
	reqCtx, cancel := context.WithCancel(context.Background())
	rec := sampleRecord("tw_cancel_after")
	if err := r.Take(reqCtx, app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	cancel() // must not stop worker
	close(gate)
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)
	if pin.releases.Load() != 0 {
		t.Fatalf("releases=%d", pin.releases.Load())
	}
}

// blockedAmbiguousSetup builds a capacity-1 reconciler whose tw_queue_a
// record stays blocked in the store until closeBlock is called.
type blockedAmbiguousSetup struct {
	r          *app.AmbiguousAppendReconciler
	pins       *app.GenerationPinTracker
	store      *controllableAmbiguousStore
	backing    *workstore.MemoryStore
	closeBlock func()
}

func newBlockedAmbiguousSetup(t *testing.T, storeID string) *blockedAmbiguousSetup {
	t.Helper()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: storeID})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	blockA := make(chan struct{})
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		if r.WorkID == "tw_queue_a" {
			select {
			case <-blockA:
				return backing.AppendIntentOutcome(ctx, r)
			case <-ctx.Done():
				return terminalwork.AppendIntentOutcome{}, ctx.Err()
			}
		}
		return backing.AppendIntentOutcome(ctx, r)
	})
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		if workID == "tw_queue_a" {
			select {
			case <-blockA:
			case <-ctx.Done():
				return terminalwork.WorkRecord{}, false, ctx.Err()
			}
		}
		return backing.LookupIntent(ctx, workID)
	})
	pins := app.NewGenerationPinTracker()
	return &blockedAmbiguousSetup{
		r:          newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 1}),
		pins:       pins,
		store:      store,
		backing:    backing,
		closeBlock: sync.OnceFunc(func() { close(blockA) }),
	}
}

func (s *blockedAmbiguousSetup) fillA(t *testing.T) (*countingPin, terminalwork.WorkRecord) {
	t.Helper()
	pinA := &countingPin{}
	recA := sampleRecord("tw_queue_a")
	if err := s.r.Take(context.Background(), app.AmbiguousAppend{WorkID: recA.WorkID, Record: recA, Pin: pinA}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, s.r, 1)
	return pinA, recA
}

// canceledTake runs Take under a cancelable context, cancels it while the
// queue is full, and requires Take to return promptly with nil error.
func canceledTake(t *testing.T, r *app.AmbiguousAppendReconciler, rec terminalwork.WorkRecord, pin *countingPin) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- r.Take(ctx, app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin})
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("canceled queue-full Take: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled queue-full Take did not return")
	}
}

func TestAmbiguousAppend_QueueFullCancelMovesToOverflowAndRetainsPin(t *testing.T) {
	t.Parallel()
	// Register before newBlockedAmbiguousSetup so Shutdown cleanup runs first (LIFO).
	leakOpts := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, leakOpts) })

	s := newBlockedAmbiguousSetup(t, "queue-full-cancel")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	canceledTake(t, s.r, recB, pinB)
	if pinB.releases.Load() != 0 {
		t.Fatalf("B pin releases=%d want 0 after overflow transfer", pinB.releases.Load())
	}
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want A queued + B overflow", got)
	}

	s.closeBlock()
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 2)
	if pinB.releases.Load() != 0 {
		t.Fatalf("B pin released early: %d", pinB.releases.Load())
	}
	rowB, found, err := s.backing.LookupIntent(context.Background(), recB.WorkID)
	if err != nil || !found || rowB.State != sdk.WorkStatePending {
		t.Fatalf("B must promote under retained ownership; row=%+v found=%v err=%v", rowB, found, err)
	}
	if !s.pins.OwnershipSafe(recB.WorkID) {
		t.Fatal("B generation pin must remain through terminal ownership")
	}

	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	if pinB.releases.Load() != 1 || pinA.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d", pinA.releases.Load(), pinB.releases.Load())
	}
	if s.r.Pending() != 0 || s.pins.Len() != 0 || s.pins.EntryCount() != 0 {
		t.Fatalf("empty after terminal; pending=%d len=%d entries=%d", s.r.Pending(), s.pins.Len(), s.pins.EntryCount())
	}
}

func TestAmbiguousAppend_QueueFullNoCancelStillParksUntilCapacity(t *testing.T) {
	t.Parallel()
	s := newBlockedAmbiguousSetup(t, "queue-full-park")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.r.Take(context.Background(), app.AmbiguousAppend{WorkID: recB.WorkID, Record: recB, Pin: pinB})
	}()
	select {
	case err := <-errCh:
		t.Fatalf("queue-full Take without cancellation must wait for capacity; got %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	if pinB.releases.Load() != 0 {
		t.Fatalf("pinB releases=%d want 0 while caller-owned", pinB.releases.Load())
	}
	if got := s.r.Pending(); got != 1 {
		t.Fatalf("pending=%d want only queued A while B is caller-owned", got)
	}

	s.closeBlock()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Take after capacity: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Take did not admit B after capacity opened")
	}
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 2)
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	if pinA.releases.Load() != 1 || pinB.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d", pinA.releases.Load(), pinB.releases.Load())
	}
}

func TestAmbiguousAppend_OverflowFullCanceledStillRetainsCallerPinUntilDrain(t *testing.T) {
	t.Parallel()
	s := newBlockedAmbiguousSetup(t, "queue-full-overflow")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	canceledTake(t, s.r, recB, pinB)
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want A queued + B overflow", got)
	}

	pinC := &countingPin{}
	recC := sampleRecord("tw_queue_c")
	ctxC, cancelC := context.WithCancel(context.Background())
	cancelC()
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.r.Take(ctxC, app.AmbiguousAppend{WorkID: recC.WorkID, Record: recC, Pin: pinC})
	}()
	select {
	case err := <-errCh:
		t.Fatalf("overflow-full canceled Take must retain caller ownership, not drop work: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	if pinC.releases.Load() != 0 {
		t.Fatalf("C pin releases=%d want 0 while caller-owned", pinC.releases.Load())
	}
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want A + B overflow; C still caller-owned", got)
	}

	s.closeBlock()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Take after drain opened overflow room: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Take did not transfer after drain opened overflow room")
	}
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 3)
	for name, pin := range map[string]*countingPin{"A": pinA, "B": pinB, "C": pinC} {
		if pin.releases.Load() != 0 {
			t.Fatalf("%s pin released early: %d", name, pin.releases.Load())
		}
	}
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	s.pins.MarkTerminal(recC.WorkID)
	if pinA.releases.Load() != 1 || pinB.releases.Load() != 1 || pinC.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d C=%d", pinA.releases.Load(), pinB.releases.Load(), pinC.releases.Load())
	}
}

func TestAmbiguousAppend_ShutdownDrainsOverflowBeforeStopping(t *testing.T) {
	t.Parallel()
	s := newBlockedAmbiguousSetup(t, "queue-full-shutdown")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	canceledTake(t, s.r, recB, pinB)
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want A queued + B overflow", got)
	}

	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- s.r.Shutdown(context.Background()) }()
	select {
	case err := <-shutdownErr:
		t.Fatalf("Shutdown returned while overflow work remained: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	s.closeBlock()
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not drain overflow and stop")
	}
	if s.r.Pending() != 0 {
		t.Fatalf("pending=%d want drained", s.r.Pending())
	}
	waitTrackerLen(t, s.pins, 2)
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	if pinA.releases.Load() != 1 || pinB.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d", pinA.releases.Load(), pinB.releases.Load())
	}
}

// Claim: with the recovery queue full, a non-Try settle accept still
// attempts the durable append first (a healthy store is not gated on
// recovery capacity); on an ambiguous outcome with a canceled context the
// handoff transfers to the bounded overflow instead of parking or
// rejecting, and the pin stays retained until terminal classification
// (source: append-first ownership contract; mutant: reserve-before-append
// rejects IntentAmbiguous accepts as IntentRejected with zero appends).
func TestAmbiguousAppend_IntentServiceQueueFullTransfersToOverflowOnCancel(t *testing.T) {
	t.Parallel()
	s := newBlockedAmbiguousSetup(t, "queue-full-intent")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	var settleWorkID atomic.Value // string
	s.store.setAppend(func(_ context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		if r.WorkID != "tw_queue_a" {
			settleWorkID.Store(r.WorkID)
		}
		return terminalwork.AppendIntentOutcome{}, errors.New("append outcome unknown")
	})

	svc := app.NewIntentService(intentStoreAdapter{s.store}, app.IntentServiceConfig{
		Pins:             s.pins,
		AmbiguousHandoff: s.r,
	})
	pin := &countingPin{}
	ctx, cancel := context.WithCancel(genpin.WithRetainer(context.Background(), &staticRetainer{inst: "i", id: "1", pin: pin}))
	cancel()
	appendsBefore := s.store.appendCalls.Load()
	outcome, err := svc.AcceptSettleFailureWithOwnership(ctx, settleInput("req-full-overflow", "a"))
	if outcome != app.IntentAmbiguous || !errors.Is(err, app.ErrAppendReconcileAmbiguous) {
		t.Fatalf("got outcome=%v err=%v want IntentAmbiguous + ErrAppendReconcileAmbiguous", outcome, err)
	}
	if got := s.store.appendCalls.Load(); got <= appendsBefore {
		t.Fatalf("append must be attempted before handoff: before=%d after=%d", appendsBefore, got)
	}
	if pin.releases.Load() != 0 {
		t.Fatalf("pin releases=%d want 0 (transferred to overflow, still owned)", pin.releases.Load())
	}
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want 2 (queued A + overflow settle)", got)
	}
	workID, _ := settleWorkID.Load().(string)
	if workID == "" {
		t.Fatal("settle append never reached the store")
	}

	s.store.setAppend(nil)
	s.closeBlock()
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 2)
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(workID)
	if pinA.releases.Load() != 1 {
		t.Fatalf("A exact-one release=%d", pinA.releases.Load())
	}
	settleDeadline := time.Now().Add(2 * time.Second)
	for pin.releases.Load() != 1 && time.Now().Before(settleDeadline) {
		time.Sleep(time.Millisecond)
	}
	if pin.releases.Load() != 1 {
		t.Fatalf("settle exact-one release=%d", pin.releases.Load())
	}
	waitTrackerLen(t, s.pins, 0)
}

// Claim: a live-context Take already parked on queue capacity when Shutdown
// begins keeps ownership of its pin until the worker drains and admits it;
// Shutdown must not wake it into ErrNotRunning and release the pin.
// (source: Take ownership contract; mutant: !accepting branch releases
// parked admitted waiters on the Shutdown broadcast.)
func TestAmbiguousAppend_ShutdownKeepsLiveCapacityWaiterOwnership(t *testing.T) {
	t.Parallel()
	s := newBlockedAmbiguousSetup(t, "shutdown-live-waiter")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.r.Take(context.Background(), app.AmbiguousAppend{WorkID: recB.WorkID, Record: recB, Pin: pinB})
	}()
	select {
	case err := <-errCh:
		t.Fatalf("live queue-full Take returned before capacity opened: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	if pinB.releases.Load() != 0 {
		t.Fatalf("pinB releases=%d want 0 while caller-owned", pinB.releases.Load())
	}

	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- s.r.Shutdown(context.Background()) }()
	select {
	case err := <-errCh:
		t.Fatalf("Shutdown released the parked live waiter instead of keeping its pin: %v pinB releases=%d", err, pinB.releases.Load())
	case <-time.After(80 * time.Millisecond):
	}
	if pinB.releases.Load() != 0 {
		t.Fatalf("pinB releases=%d want 0 while Shutdown drains", pinB.releases.Load())
	}

	s.closeBlock()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Take after drain: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live waiter was not admitted after drain")
	}
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not finish after admitting the waiter")
	}
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 2)
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	if pinA.releases.Load() != 1 || pinB.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d", pinA.releases.Load(), pinB.releases.Load())
	}
}

// Claim: with queue and overflow both full, a canceled Take parked when
// Shutdown begins transfers to reconciler ownership once the drain opens
// room; Shutdown must not stop the worker out from under it and make it
// release its pin with ErrNotRunning.
// (source: Take ownership contract; mutant: idleLocked ignores parked
// waiters so the worker exits at empty and the waiter wakes to !started.)
// GOMAXPROCS(1) makes the worker-exit interleaving deterministic: the
// single P runs the worker from final removal straight into its exit
// path before the woken waiter can reacquire the lock.
func TestAmbiguousAppend_ShutdownDrainsDoubleFullCanceledWaiter(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	s := newBlockedAmbiguousSetup(t, "shutdown-double-full")
	defer s.closeBlock()
	pinA, recA := s.fillA(t)

	pinB := &countingPin{}
	recB := sampleRecord("tw_queue_b")
	canceledTake(t, s.r, recB, pinB)
	if got := s.r.Pending(); got != 2 {
		t.Fatalf("pending=%d want A queued + B overflow", got)
	}

	pinC := &countingPin{}
	recC := sampleRecord("tw_queue_c")
	ctxC, cancelC := context.WithCancel(context.Background())
	cancelC()
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.r.Take(ctxC, app.AmbiguousAppend{WorkID: recC.WorkID, Record: recC, Pin: pinC})
	}()
	select {
	case err := <-errCh:
		t.Fatalf("double-full canceled Take returned before drain: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	if pinC.releases.Load() != 0 {
		t.Fatalf("pinC releases=%d want 0 while caller-owned", pinC.releases.Load())
	}

	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- s.r.Shutdown(context.Background()) }()
	select {
	case err := <-shutdownErr:
		t.Fatalf("Shutdown returned while queued/overflow work remained: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	s.closeBlock()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("canceled double-full Take must transfer during Shutdown drain, got: %v pinC releases=%d", err, pinC.releases.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter never transferred during Shutdown drain")
	}
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not finish after draining the transferred waiter")
	}
	waitPending(t, s.r, 0)
	waitTrackerLen(t, s.pins, 3)
	s.pins.MarkTerminal(recA.WorkID)
	s.pins.MarkTerminal(recB.WorkID)
	s.pins.MarkTerminal(recC.WorkID)
	if pinA.releases.Load() != 1 || pinB.releases.Load() != 1 || pinC.releases.Load() != 1 {
		t.Fatalf("exact-one releases: A=%d B=%d C=%d", pinA.releases.Load(), pinB.releases.Load(), pinC.releases.Load())
	}
}

// Claim: Take with an already-canceled context that is admitted without
// waiting for capacity spawns no goroutine; context.AfterFunc must only
// be registered when the call is about to park on the capacity condition.
// (source: "no per-item goroutines" construction contract; mutant:
// unconditional AfterFunc registration spawns an unjoined goroutine per
// pre-canceled Take because stop() cannot recall an already-started
// callback.)
// GOMAXPROCS(1) keeps spawned callback goroutines queued on the single P
// while this goroutine loops, so the count is observable before any yield.
func TestAmbiguousAppend_PreCanceledTakeSpawnsNoAfterFuncGoroutine(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "pre-canceled-take"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 64})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const takes = 32
	recs := make([]terminalwork.WorkRecord, 0, takes)
	pinList := make([]*countingPin, 0, takes)
	before := runtime.NumGoroutine()
	for i := range takes {
		rec := sampleRecord("tw_afc_" + strconv.Itoa(i))
		pin := &countingPin{}
		if err := r.Take(ctx, app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
			t.Fatalf("pre-canceled Take %d: %v", i, err)
		}
		recs = append(recs, rec)
		pinList = append(pinList, pin)
	}
	if spawned := runtime.NumGoroutine() - before; spawned != 0 {
		t.Fatalf("pre-canceled admitted Takes spawned %d goroutines, want 0", spawned)
	}

	waitPending(t, r, 0)
	waitTrackerLen(t, pins, takes)
	for _, pin := range pinList {
		if pin.releases.Load() != 0 {
			t.Fatalf("pin released early: %d", pin.releases.Load())
		}
	}
	for _, rec := range recs {
		pins.MarkTerminal(rec.WorkID)
	}
	for _, pin := range pinList {
		if pin.releases.Load() != 1 {
			t.Fatalf("exact-one release=%d want 1", pin.releases.Load())
		}
	}
	waitTrackerLen(t, pins, 0)
}

func TestAmbiguousAppend_DuplicateSameWorkIDOneItem(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "dup-same"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	gate := make(chan struct{})
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		<-gate
		return backing.AppendIntentOutcome(ctx, r)
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	rec := sampleRecord("tw_dup_same")
	pin1 := &countingPin{}
	pin2 := &countingPin{}
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin1}); err != nil {
		t.Fatal(err)
	}
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin2}); err != nil {
		t.Fatal(err)
	}
	if r.Pending() != 1 {
		t.Fatalf("pending=%d want 1", r.Pending())
	}
	if pin2.releases.Load() != 1 {
		t.Fatalf("loser releases=%d", pin2.releases.Load())
	}
	close(gate)
	waitPending(t, r, 0)
	if pin1.releases.Load() != 0 {
		t.Fatalf("winner released=%d", pin1.releases.Load())
	}
}

func TestAmbiguousAppend_ConflictingDuplicate(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "dup-conflict"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	gate := make(chan struct{})
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		<-gate
		return backing.AppendIntentOutcome(ctx, r)
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	rec := sampleRecord("tw_dup_conflict")
	conflict := rec
	conflict.Versions.RatingID = "other"
	pin1 := &countingPin{}
	pin2 := &countingPin{}
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin1}); err != nil {
		t.Fatal(err)
	}
	err = r.Take(context.Background(), app.AmbiguousAppend{WorkID: conflict.WorkID, Record: conflict, Pin: pin2})
	if !errors.Is(err, app.ErrIntentReplayConflict) {
		t.Fatalf("got %v want conflict", err)
	}
	if pin2.releases.Load() != 1 {
		t.Fatalf("loser releases=%d", pin2.releases.Load())
	}
	close(gate)
	waitPending(t, r, 0)
}

func TestAmbiguousAppend_TerminalBetweenLookupAndBindRejectsPublish(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "term-race"})
	if err != nil {
		t.Fatal(err)
	}
	rec := sampleRecord("tw_term_race")
	if _, err := backing.AppendIntentOutcome(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	afterLookup := make(chan struct{})
	afterTerminal := make(chan struct{})
	store.setAppend(func(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		return terminalwork.AppendIntentOutcome{Replay: true}, nil
	})
	var lookups atomic.Int32
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		n := lookups.Add(1)
		if n == 1 {
			row, found, err := backing.LookupIntent(ctx, workID)
			if err != nil || !found {
				return row, found, err
			}
			close(afterLookup)
			<-afterTerminal
			return row, true, nil
		}
		return terminalwork.WorkRecord{}, false, errors.New("transient after terminal")
	})

	pins := app.NewGenerationPinTracker()
	execGen := &snapshotgen.ExecutableGeneration{ID: 7, Version: "v"}
	var bindCalls atomic.Int32
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{
		Capacity: 4,
		ExecutablePending: countingExecutableBinder{
			inner: executableBinder{gen: execGen},
			calls: &bindCalls,
		},
	})
	pin := &countingPin{}
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	<-afterLookup
	pins.MarkTerminal(rec.WorkID)
	close(afterTerminal)
	waitPending(t, r, 0)
	if bindCalls.Load() != 0 {
		t.Fatalf("PublishBound must not Bind after terminal; calls=%d", bindCalls.Load())
	}
	if pins.Len() != 0 || pins.EntryCount() != 0 {
		t.Fatalf("zero holds required; len=%d entries=%d", pins.Len(), pins.EntryCount())
	}
	if pin.releases.Load() != 1 {
		t.Fatalf("candidate releases=%d want 1", pin.releases.Load())
	}
	if execGen.PendingWorkCount() != 0 {
		t.Fatalf("exec pending=%d", execGen.PendingWorkCount())
	}
}

func TestAmbiguousAppend_PromoteErrorThenProcessorVisibleDrains(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "promote-class"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	var promoteN atomic.Int32
	store.setPromote(func(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
		n := promoteN.Add(1)
		if n == 1 {
			// Commit promote, then return error.
			if err := backing.PromotePending(ctx, cmd); err != nil {
				return err
			}
			return errors.New("promote ack lost")
		}
		return backing.PromotePending(ctx, cmd)
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	pin := &countingPin{}
	rec := sampleRecord("tw_promote_class")
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)
	if pin.releases.Load() != 0 {
		t.Fatalf("tracker must retain ownership; releases=%d", pin.releases.Load())
	}
	row, found, err := backing.LookupIntent(context.Background(), rec.WorkID)
	if err != nil || !found || row.State != sdk.WorkStatePending {
		t.Fatalf("row=%+v found=%v err=%v", row, found, err)
	}
}

func TestAmbiguousAppend_TerminalRowReleases(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "term-row"})
	if err != nil {
		t.Fatal(err)
	}
	rec := sampleRecord("tw_term_row")
	if _, err := backing.AppendIntentOutcome(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := backing.PromotePending(context.Background(), terminalwork.PromotePendingCommand{WorkID: rec.WorkID, Now: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// Mark completed via direct state poke through quarantine/complete is heavy;
	// use lookup override returning terminal.
	store := &controllableAmbiguousStore{inner: backing}
	store.setAppend(func(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		return terminalwork.AppendIntentOutcome{Replay: true}, nil
	})
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		row, found, err := backing.LookupIntent(ctx, workID)
		if err != nil || !found {
			return row, found, err
		}
		row.State = sdk.WorkStateCompleted
		return row, true, nil
	})
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 4})
	pin := &countingPin{}
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, r, 0)
	if pins.Len() != 0 || pin.releases.Load() != 1 {
		t.Fatalf("pins=%d releases=%d", pins.Len(), pin.releases.Load())
	}
}

func TestAmbiguousAppend_ShutdownDBDownTimesOutThenRecovers(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "shutdown-db"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	var down atomic.Bool
	down.Store(true)
	store.setAppend(func(ctx context.Context, r terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
		if down.Load() {
			return terminalwork.AppendIntentOutcome{}, errors.New("db down")
		}
		return backing.AppendIntentOutcome(ctx, r)
	})
	store.setLookup(func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
		if down.Load() {
			return terminalwork.WorkRecord{}, false, errors.New("lookup down")
		}
		return backing.LookupIntent(ctx, workID)
	})
	pins := app.NewGenerationPinTracker()
	r, err := app.NewAmbiguousAppendReconciler(store, app.AmbiguousAppendReconcilerConfig{
		Capacity: 4, Pins: pins,
		RetryMin: time.Millisecond, RetryMax: 5 * time.Millisecond,
		After: func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				d = time.Millisecond
			}
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		OperationLimit: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	pin := &countingPin{}
	rec := sampleRecord("tw_shutdown_db")
	if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
		t.Fatal(err)
	}
	waitPending(t, r, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err = r.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v want deadline", err)
	}
	if r.Pending() != 1 || pin.releases.Load() != 0 {
		t.Fatalf("must keep queue/pin; pending=%d releases=%d", r.Pending(), pin.releases.Load())
	}

	down.Store(false)
	waitPending(t, r, 0)
	waitTrackerLen(t, pins, 1)

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := r.Shutdown(ctx2); err != nil {
		t.Fatalf("drain shutdown: %v", err)
	}
}

func TestAmbiguousAppend_OneWorkerRaceTakeTerminalShutdown(t *testing.T) {
	t.Parallel()
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "race-one"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	pins := app.NewGenerationPinTracker()
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{Capacity: 64})

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := sampleRecord("tw_race_" + strconv.Itoa(i))
			pin := &countingPin{}
			_ = r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin})
			if i%4 == 0 {
				pins.MarkTerminal(rec.WorkID)
			}
		}(i)
	}
	wg.Wait()
	waitPending(t, r, 0)
}

func TestAmbiguousAppend_NoGoroutineLeakStartupShutdown(t *testing.T) {
	t.Parallel()
	leakOpts := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, leakOpts) })
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "leak"})
	if err != nil {
		t.Fatal(err)
	}
	pins := app.NewGenerationPinTracker()
	for i := range 5 {
		r, err := app.NewAmbiguousAppendReconciler(backing, app.AmbiguousAppendReconcilerConfig{
			Capacity: 4, Pins: pins,
			RetryMin: time.Millisecond, RetryMax: 5 * time.Millisecond,
			After: func(ctx context.Context, d time.Duration) error {
				if d <= 0 {
					d = time.Millisecond
				}
				timer := time.NewTimer(d)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-timer.C:
					return nil
				}
			},
			OperationLimit: time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		rec := sampleRecord("tw_leak_" + strconv.Itoa(i))
		pin := &countingPin{}
		if err := r.Take(context.Background(), app.AmbiguousAppend{WorkID: rec.WorkID, Record: rec, Pin: pin}); err != nil {
			t.Fatal(err)
		}
		waitPending(t, r, 0)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := r.Shutdown(ctx); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
	}
}
