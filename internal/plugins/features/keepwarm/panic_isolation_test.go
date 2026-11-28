package keepwarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// scriptedController lets each claim test decide what the provider does per
// handle, so one target can panic while a sibling in the same epoch completes
// normally.
type scriptedController struct {
	calls   atomic.Int64
	renew   func(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error)
	release func(context.Context, promptcache.ReleaseRequest) error
}

func (c *scriptedController) Renew(ctx context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
	c.calls.Add(1)
	if c.renew == nil {
		return promptcache.RenewResponse{}, nil
	}
	return c.renew(ctx, req)
}

func (c *scriptedController) Release(ctx context.Context, req promptcache.ReleaseRequest) error {
	if c.release == nil {
		return nil
	}
	return c.release(ctx, req)
}

// releaseRecorder counts released handles per handle and can panic on the
// first release it observes.
type releaseRecorder struct {
	mu        sync.Mutex
	handles   map[string]int
	panicOnce bool
}

func (r *releaseRecorder) release(_ context.Context, req promptcache.ReleaseRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handles == nil {
		r.handles = make(map[string]int)
	}
	r.handles[string(req.Handle)]++
	if r.panicOnce && len(r.handles) == 1 {
		panic("private-release-panic")
	}
	return nil
}

func (r *releaseRecorder) count(handle promptcache.Handle) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handles[string(handle)]
}

// renewedResponse restates one target as a successful renewal so a healthy
// sibling keeps a live schedule.
func renewedResponse(now time.Time, targetID promptcache.TargetID, handle promptcache.Handle) promptcache.RenewResponse {
	o := promptcache.Observation{
		ALegID: "a", BLegID: "b", BackendInstanceID: "backend",
		TargetID: targetID, GenerationID: promptcache.GenerationID(string(targetID) + "-gen"),
		Lifecycle: promptcache.LifecycleSlidingExpiry,
		Timing:    promptcache.Timing{ObservedAt: now, ExpiresAt: new(now.Add(30 * time.Minute))},
		Renewable: true, Handle: handle,
		Evidence: promptcache.CacheEvidence{TotalTokens: new(int64(1))},
	}
	return promptcache.RenewResponse{Result: promptcache.RenewResult{Status: promptcache.Renewed, Observation: &o}}
}

// epochBudgetSnapshot reads the provider budget and target count of one epoch.
// It is only called after the manager's renewal work has been joined.
func epochBudgetSnapshot(m *Manager, aLeg string) (reserved, spent int64, targets int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	epoch := m.epochs[aLeg]
	if epoch == nil {
		return 0, 0, 0
	}
	return epoch.providerReserved, epoch.providerSpent, len(epoch.targets)
}

// TestManagerRenewPanicRetiresClaimWithoutStrandingBudget pins the claim that a
// panicking provider renewal is an ordinary failed control outcome, not a
// process exit: the poisoned target is retired and released exactly once, the
// in-flight reservation returns to the epoch baseline without refunding the
// committed sibling spend, and an independent target in the same epoch still
// renews.
func TestManagerRenewPanicRetiresClaimWithoutStrandingBudget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	budget := int64(10)
	cfg := DefaultConfig()
	cfg.MaxProviderTokensPerIdleEpoch = &budget
	cfg.MaxConcurrentRenewals = 2
	recorder := &releaseRecorder{}
	ctl := &scriptedController{
		renew: func(_ context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			if string(req.Handle) == "opaque-bad" {
				panic("private-renew-panic")
			}
			return renewedResponse(clock.Now(), "good", promptcache.Handle("opaque-good")), nil
		},
		release: recorder.release,
	}
	m, err := NewManager(cfg, clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	bad := regressionObservation(now, "bad", time.Minute)
	bad.Handle = promptcache.Handle("opaque-bad")
	good := regressionObservation(now, "good", time.Minute)
	good.Handle = promptcache.Handle("opaque-good")
	armed := m.ArmFromCommittedTurn(ArmInput{
		ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
		Observations:      []promptcache.Observation{bad, good},
		BackendInstanceID: "backend", Controller: ctl,
	})
	if !armed.Armed || armed.TargetCount != 2 {
		t.Fatalf("arm = %+v", armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(context.Background())
	m.renewWG.Wait()
	if got := ctl.calls.Load(); got != 2 {
		t.Fatalf("renewal attempts = %d, want exactly one per claim (no retry)", got)
	}
	events := m.Metrics().Events
	if events[metricRenewPanic] != 1 || events["control_error"] != 1 || events["renewed"] != 1 {
		t.Fatalf("events = %v, want one renew_panic, one control_error and one renewed", events)
	}
	if got := m.ActiveTargetCount(); got != 1 {
		t.Fatalf("active targets = %d, want the healthy sibling retained", got)
	}
	reserved, spent, targets := epochBudgetSnapshot(m, "a")
	if reserved != 0 || spent != 2 || targets != 1 {
		t.Fatalf("reserved=%d spent=%d targets=%d, want 0/2/1", reserved, spent, targets)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.count(promptcache.Handle("opaque-bad")); got != 1 {
		t.Fatalf("poisoned handle releases = %d, want exactly one", got)
	}
}

// clockPanicRecorder is an injected clock that panics once on demand. A
// provider callback arms it, so the next read is provably the completion's
// reschedule read rather than an admission or claim read.
type clockPanicRecorder struct {
	mu       sync.Mutex
	now      time.Time
	armPanic atomic.Bool
}

func (c *clockPanicRecorder) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.armPanic.CompareAndSwap(true, false) {
		panic("private-completion-panic")
	}
	return c.now
}

func (c *clockPanicRecorder) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// panicOnceClock panics on one injected read and reports that read. The
// scheduler cycle reads its clock before it mutates any claim, so the panic
// observes a generation whose state is still known-clean.
type panicOnceClock struct {
	mu         sync.Mutex
	now        time.Time
	panicNext  bool
	onPanic    func()
	panicCount int
}

func (c *panicOnceClock) Now() time.Time {
	c.mu.Lock()
	if c.panicNext {
		c.panicNext = false
		c.panicCount++
		onPanic := c.onPanic
		c.mu.Unlock()
		if onPanic != nil {
			onPanic()
		}
		panic("private-scheduler-panic")
	}
	defer c.mu.Unlock()
	return c.now
}

func (c *panicOnceClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *panicOnceClock) arm(onPanic func()) {
	c.mu.Lock()
	c.panicNext = true
	c.onPanic = onPanic
	c.mu.Unlock()
}

func (c *panicOnceClock) panics() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.panicCount
}

func TestManagerCompletionPanicCompensatesClaim(t *testing.T) {
	t.Parallel()
	for _, status := range []promptcache.RenewStatus{promptcache.Renewed, promptcache.ColdRecreated} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
			cfg := DefaultConfig()
			cfg.MaxProviderTokensPerIdleEpoch = new(int64(10))
			cfg.ContinueAfterColdRecreate = true
			cfg.MaxColdRecreatesPerIdleEpoch = 1
			clock := &clockPanicRecorder{now: now}
			recorder := &releaseRecorder{}
			ctl := &scriptedController{
				renew: func(_ context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
					if string(req.Handle) != "original" {
						return renewedResponse(now, "sibling", req.Handle), nil
					}
					resp := renewedResponse(now, "target", promptcache.Handle("replacement"))
					resp.Result.Status = status
					clock.armPanic.Store(true)
					return resp, nil
				},
				release: recorder.release,
			}
			m, err := NewManager(cfg, clock, Hooks{})
			if err != nil {
				t.Fatal(err)
			}
			poisoned := regressionObservation(now, "target", time.Minute)
			poisoned.Handle = promptcache.Handle("original")
			sibling := regressionObservation(now, "sibling", 5*time.Minute)
			sibling.Handle = promptcache.Handle("sibling")
			armed := m.ArmFromCommittedTurn(ArmInput{
				ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
				Observations:      []promptcache.Observation{poisoned, sibling},
				BackendInstanceID: "backend", Controller: ctl,
			})
			if armed.TargetCount != 2 {
				t.Fatal(armed)
			}
			clock.Advance(55 * time.Second)
			// No scheduler or second admission can consume the injected clock read.
			job := m.claimDue(t.Context(), false)
			if job == nil {
				t.Fatal("renewal not admitted")
			}
			m.runRenewalJob(t.Context(), job)
			if events := m.Metrics().Events; events[metricCompletionPanic] != 1 || events["control_error"] != 1 {
				t.Fatalf("events = %v, want one completion panic and control error", events)
			}
			reserved, spent, targets := epochBudgetSnapshot(m, "a")
			if reserved != 0 || spent != 1 || targets != 1 || m.running != 0 {
				t.Fatalf("reserved/spent/targets/running = %d/%d/%d/%d, want 0/1/1/0", reserved, spent, targets, m.running)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := m.Quiesce(ctx); err != nil {
				t.Fatal(err)
			}
			for _, handle := range []string{"original", "replacement", "sibling"} {
				if n := recorder.count(promptcache.Handle(handle)); n != 1 {
					t.Errorf("handle %q released %d times, want one", handle, n)
				}
			}
		})
	}
}

func TestManagerStaleReplacementPreservesHandleOwnership(t *testing.T) {
	t.Parallel()
	t.Run("active new owner", func(t *testing.T) { testStaleReplacement(t, false) })
	t.Run("retired new owner", func(t *testing.T) { testStaleReplacement(t, true) })
}

func testStaleReplacement(t *testing.T, retireNewOwner bool) {
	t.Helper()
	now := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	started, allowReturn, releasedOriginal := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releasedReplacement := make(chan struct{})
	markReplacementReleased := sync.OnceFunc(func() { close(releasedReplacement) })
	finishRenewal := sync.OnceFunc(func() { close(allowReturn) })
	defer finishRenewal()
	releases := &releaseRecorder{}
	ctl := &scriptedController{
		renew: func(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			close(started)
			<-allowReturn
			return renewedResponse(now, "target", promptcache.Handle("new-owner")), nil
		},
		release: func(ctx context.Context, req promptcache.ReleaseRequest) error {
			err := releases.release(ctx, req)
			switch string(req.Handle) {
			case "opaque":
				close(releasedOriginal)
			case "new-owner":
				markReplacementReleased()
			}
			return err
		},
	}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	clock.Advance(55 * time.Second)
	m.RunDue(ctx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("renewal did not start")
	}
	newOwner := regressionObservation(now, "target", 5*time.Minute)
	newOwner.Handle = promptcache.Handle("new-owner")
	if armed := armTestTarget(t, m, ctl, newOwner); !armed.Armed {
		t.Fatal(armed)
	}
	wantActive := 1
	if retireNewOwner {
		m.EndSession(newOwner.ALegID)
		select {
		case <-releasedReplacement:
		case <-ctx.Done():
			t.Fatal("new owner did not release its handle before old renewal returned")
		}
		wantActive = 0
	}
	finishRenewal()
	m.renewWG.Wait()
	select {
	case <-releasedOriginal:
	case <-ctx.Done():
		t.Fatal("original handle was not released")
	}
	if m.Metrics().Events["stale_result"] != 1 || m.ActiveTargetCount() != wantActive {
		t.Fatal("late completion changed the newer epoch's ownership")
	}
	if err := m.Quiesce(ctx); err != nil {
		t.Fatal(err)
	}
	maxReleases := 1
	if retireNewOwner {
		maxReleases = 2
	}
	if n := releases.count(newOwner.Handle); n < 1 || n > maxReleases {
		t.Fatalf("new owner's handle released %d times, want 1–%d", n, maxReleases)
	}
}

func TestManagerFencesQueuedStaleHandleRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		releaseStarts bool
	}{
		{name: "arm before release"},
		{name: "arm during release", releaseStarts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
				clock := &testClock{now: now}
				newOwner := regressionObservation(now, "target", 5*time.Minute)
				newOwner.Handle = promptcache.Handle("new-owner")
				renewStarted, allowRenew := make(chan struct{}), make(chan struct{})
				allowOriginalRelease, allowReplacementRelease := make(chan struct{}), make(chan struct{})
				finishRenew := sync.OnceFunc(func() { close(allowRenew) })
				finishOriginal := sync.OnceFunc(func() { close(allowOriginalRelease) })
				finishReplacement := sync.OnceFunc(func() { close(allowReplacementRelease) })
				var replaced atomic.Int64
				ctl := &scriptedController{
					renew: func(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
						close(renewStarted)
						<-allowRenew
						return renewedResponse(now, "target", newOwner.Handle), nil
					},
					release: func(_ context.Context, req promptcache.ReleaseRequest) error {
						switch string(req.Handle) {
						case "opaque":
							<-allowOriginalRelease
						case "new-owner":
							replaced.Add(1)
							<-allowReplacementRelease
						}
						return nil
					},
				}
				m, err := NewManager(DefaultConfig(), clock, Hooks{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = m.Quiesce(t.Context()) }()
				defer finishRenew()
				defer finishOriginal()
				defer finishReplacement()
				if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
					t.Fatal(armed)
				}
				clock.Advance(55 * time.Second)
				m.RunDue(t.Context())
				<-renewStarted
				m.BeginForegroundTurn("a")
				finishRenew()
				synctest.Wait()

				if tc.releaseStarts {
					finishOriginal()
					synctest.Wait()
					if replaced.Load() != 1 {
						t.Fatal("stale replacement release did not start")
					}
				}
				armed := armTestTarget(t, m, ctl, newOwner)
				if armed.Armed == tc.releaseStarts {
					t.Fatalf("unexpected arm result: %+v", armed)
				}
				if !tc.releaseStarts {
					finishOriginal()
					synctest.Wait()
					if replaced.Load() != 0 {
						t.Fatal("queued stale release reached the live handle")
					}
				}
				finishReplacement()
				if err := m.Quiesce(t.Context()); err != nil {
					t.Fatal(err)
				}
				if replaced.Load() != 1 {
					t.Fatalf("replacement handle released %d times, want one", replaced.Load())
				}
			})
		})
	}
}

func TestManagerAccountingCapacityPreventsUntrackedProviderWork(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	reconciliation := &AccountingReconciliation{}
	for range maxAccountingSlots {
		if !reconciliation.reserve() {
			t.Fatal("capacity refused an available slot")
		}
	}
	m, err := NewManager(DefaultConfig(), clock, Hooks{
		Accounting: func(context.Context, RenewalRecord) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	m.EnableAccountingReplay(reconciliation)
	ctl := &testController{}
	if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(t.Context())
	m.renewWG.Wait()
	if ctl.calls.Load() != 0 || m.running != 0 || m.Metrics().Events["accounting_capacity"] != 1 {
		t.Fatal("a full reconciliation owner did not settle admission before provider I/O")
	}
	reconciliation.finish(nil)
	next := regressionObservation(clock.Now(), "target", time.Minute)
	next.Handle = promptcache.Handle("next-observation")
	if armed := armTestTarget(t, m, ctl, next); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.Quiesce(ctx); err != nil {
		t.Fatal(err)
	}
	if ctl.calls.Load() != 1 || reconciliation.used != maxAccountingSlots-1 {
		t.Fatal("successful delivery did not return its slot")
	}
}

func TestManagerRecordsInvalidAccountingAsUnavailable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	operation := make(chan string, 1)
	delivered := make(chan RenewalRecord, 1)
	ctl := &scriptedController{
		renew: func(_ context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			operation <- req.OperationID
			resp := renewedResponse(now, "target", promptcache.Handle("replacement"))
			resp.Accounting = &promptcache.AccountingEvidence{
				InputTokens: new(int64(-1)),
				Presence:    aipapi.UsagePresence{InputTokens: true},
				Source:      promptcache.AccountingSourceProviderReported,
				Authority:   promptcache.AccountingAuthorityAuthoritative,
				Plane:       promptcache.AccountingPlaneProviderBillable,
				DedupeKey:   req.OperationID,
			}
			return resp, nil
		},
	}
	reconciliation := &AccountingReconciliation{}
	m, err := NewManager(DefaultConfig(), clock, Hooks{
		Accounting: func(_ context.Context, record RenewalRecord) error {
			if record.Accounting != nil || !record.UsageUnknown {
				return errors.New("sink requires valid usage or an unavailable record")
			}
			delivered <- record
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.EnableAccountingReplay(reconciliation)
	if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(t.Context())
	m.renewWG.Wait()
	if err := m.Quiesce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if pending := reconciliation.PendingAll(); len(pending) != 0 {
		t.Fatalf("invalid usage stranded an accounting slot: %+v", pending)
	}
	select {
	case record := <-delivered:
		if record.OperationID == "" || record.OperationID != <-operation || !errors.Is(record.Err, promptcache.ErrInvalid) {
			t.Fatalf("unexpected unavailable evidence: %+v", record)
		}
	default:
		t.Fatal("no unavailable evidence was delivered")
	}
}

func TestManagerAccountingPanicRetainsEvidenceForIdempotentReplay(t *testing.T) {
	t.Parallel()
	for _, committedBeforePanic := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed_before_panic=%v", committedBeforePanic), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
			clock := &testClock{now: now}
			reconciliation := &AccountingReconciliation{}
			store := map[string]int64{}
			var originalOperation string
			calls := 0
			m, err := NewManager(DefaultConfig(), clock, Hooks{
				Accounting: func(_ context.Context, record RenewalRecord) error {
					calls++
					total := *record.Accounting.TotalTokens
					if calls == 1 {
						originalOperation = record.OperationID
						if committedBeforePanic {
							store[record.OperationID] = total
						}
						*record.Accounting.TotalTokens = 99
						panic("private-accounting-panic")
					}
					if old, exists := store[record.OperationID]; exists && old != total {
						return errors.New("same operation with different evidence")
					}
					store[record.OperationID] = total
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			m.EnableAccountingReplay(reconciliation)
			ctl := &scriptedController{renew: func(_ context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
				resp := renewedResponse(now, "target", req.Handle)
				resp.Accounting = panicTestAccountingEvidence()
				return resp, nil
			}}
			if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
				t.Fatal(armed)
			}
			clock.Advance(55 * time.Second)
			m.RunDue(t.Context())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := m.Quiesce(ctx); err != nil {
				t.Fatal(err)
			}
			events := m.Metrics().Events
			if calls != 1 || originalOperation == "" || events["accounting_error"] != 1 ||
				events[metricAccountingPanic] != 1 || events["accounting_pending"] != 1 {
				t.Fatalf("calls=%d operation=%q events=%v, want one unretried ambiguous delivery", calls, originalOperation, events)
			}
			pending := reconciliation.Pending("a")
			if len(pending) != 1 || pending[0] != (PendingAccounting{OperationID: originalOperation, Disposition: "delivery_unconfirmed"}) {
				t.Fatalf("pending after quiesce = %v, want the original obligation", pending)
			}
			if len(reconciliation.Pending("other")) != 0 || reconciliation.Replay(ctx, "other", originalOperation) != ErrAccountingNotPending {
				t.Fatal("another A-leg can see or replay the held obligation")
			}
			if err := reconciliation.Replay(ctx, "a", originalOperation); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || len(store) != 1 || store[originalOperation] != 4 ||
				len(reconciliation.Pending("a")) != 0 || reconciliation.used != 0 {
				t.Fatalf("calls=%d store=%v held slots=%d, want exactly the original usage and no held slot", calls, store, reconciliation.used)
			}
		})
	}
}

func panicTestAccountingEvidence() *promptcache.AccountingEvidence {
	return &promptcache.AccountingEvidence{
		TotalTokens: new(int64(4)), Presence: aipapi.UsagePresence{TotalTokens: true},
		Source: promptcache.AccountingSourceProviderReported, Authority: promptcache.AccountingAuthorityAuthoritative,
		Plane: promptcache.AccountingPlaneProviderBillable, DedupeKey: "provider",
	}
}

// TestManagerReleasePanicKeepsQueueDraining pins the cleanup boundary: a
// panicking provider release neither ends the process nor stops the queue, so
// every detached handle is still released exactly once and Quiesce joins the
// release worker.
func TestManagerReleasePanicKeepsQueueDraining(t *testing.T) {
	t.Parallel()
	if keepwarmPanicSubprocess(t) {
		return
	}
	now := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	recorder := &releaseRecorder{panicOnce: true}
	ctl := &scriptedController{release: recorder.release}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	one := regressionObservation(now, "one", time.Minute)
	one.Handle = promptcache.Handle("opaque-one")
	two := regressionObservation(now, "two", time.Minute)
	two.Handle = promptcache.Handle("opaque-two")
	armed := m.ArmFromCommittedTurn(ArmInput{ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(), Observations: []promptcache.Observation{one, two}, BackendInstanceID: "backend", Controller: ctl})
	if !armed.Armed {
		t.Fatal(armed)
	}
	m.BeginForegroundTurn("a")
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, handle := range []promptcache.Handle{promptcache.Handle("opaque-one"), promptcache.Handle("opaque-two")} {
		if got := recorder.count(handle); got != 1 {
			t.Fatalf("handle %q releases = %d, want exactly one", handle, got)
		}
	}
	events := m.Metrics().Events
	if events[metricReleasePanic] != 1 || events["cancel_foreground"] != 1 {
		t.Fatalf("events = %v, want one release_panic and one cancel_foreground", events)
	}
}

// TestManagerMetricObserverPanicDoesNotStrandManager pins the observability
// boundary: the operator metric observer runs while the manager lock is held,
// so its panic must be contained in place instead of deadlocking the manager or
// ending the process. Scheduling continues and the contained cause is counted.
func TestManagerMetricObserverPanicDoesNotStrandManager(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	m, err := NewManager(DefaultConfig(), clock, Hooks{Metric: func(string) { panic("private-metric-panic") }})
	if err != nil {
		t.Fatal(err)
	}
	if armed := armTestTarget(t, m, &testController{}, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	scheduled := make(chan struct{})
	go func() {
		m.RunDue(context.Background())
		m.renewWG.Wait()
		close(scheduled)
	}()
	select {
	case <-scheduled:
	case <-time.After(5 * time.Second):
		t.Fatal("a panicking metric observer stranded the manager")
	}
	events := m.Metrics().Events
	if events["renewed"] != 1 || events[metricObserverPanic] == 0 {
		t.Fatalf("events = %v, want the renewal recorded and the observer panic counted", events)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestManagerSchedulerLoopContainsCyclePanicAndKeepsScheduling pins the
// generation loop boundary: a cycle panic is counted, the loop retries after a
// bounded backoff, and the same generation renews a due target once its
// operator dependencies behave again.
//
//nolint:paralleltest // synctest owns the clock and timer substitution for the whole bubble
func TestManagerSchedulerLoopContainsCyclePanicAndKeepsScheduling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		panicked := make(chan struct{})
		started := make(chan struct{}, 1)
		now := time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)
		clock := &panicOnceClock{now: now}
		ctl := &scriptedController{renew: func(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			// The renewed observation must come from the injected clock, not
			// from the bubble's fake wall time, or the reschedule would look
			// expired.
			select {
			case started <- struct{}{}:
			default:
			}
			return renewedResponse(clock.Now(), "target", promptcache.Handle("opaque")), nil
		}}
		m, err := NewManager(DefaultConfig(), clock, Hooks{})
		if err != nil {
			t.Fatal(err)
		}
		if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
			t.Fatal(armed)
		}
		clock.Advance(55 * time.Second)
		// The first scheduler cycle reads the operator clock before it mutates
		// any claim, so this panic leaves no admitted slot behind.
		clock.arm(func() { close(panicked) })
		m.Start()
		select {
		case <-panicked:
		case <-time.After(5 * time.Second):
			t.Fatal("scheduler cycle never reached the panicking clock")
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("scheduler loop did not resume renewal after a contained panic")
		}
		synctest.Wait()
		if got := clock.panics(); got != 1 {
			t.Fatalf("scheduler clock panics = %d, want exactly one injected panic", got)
		}
		events := m.Metrics().Events
		if events[metricSchedulerPanic] != 1 || events["renewed"] != 1 {
			t.Fatalf("events = %v, want one scheduler_panic and one renewed", events)
		}
		if got := m.ActiveTargetCount(); got != 1 {
			t.Fatalf("active targets = %d, want the renewed target retained", got)
		}
		if err := m.Quiesce(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

type panicDeadlineContext struct{ context.Context }

func (panicDeadlineContext) Deadline() (time.Time, bool) {
	panic("private-worker-panic")
}

//nolint:paralleltest // synctest owns the clock and goroutines in the bubble
func TestManagerPoisonRenewalJobDoesNotEndTheWorkerPool(t *testing.T) {
	if keepwarmPanicSubprocess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
		clock := &testClock{now: now}
		cfg := DefaultConfig()
		cfg.MaxConcurrentRenewals = 1
		cfg.MaxProviderTokensPerIdleEpoch = new(int64(10))
		m, err := NewManager(cfg, clock, Hooks{})
		if err != nil {
			t.Fatal(err)
		}
		ctl := &scriptedController{renew: func(_ context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			return renewedResponse(now, "healthy", req.Handle), nil
		}}
		bad := regressionObservation(now, "bad", time.Minute)
		good := regressionObservation(now, "healthy", 5*time.Minute)
		good.Handle = promptcache.Handle("healthy")
		if armed := m.ArmFromCommittedTurn(ArmInput{
			ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
			Observations: []promptcache.Observation{bad, good}, BackendInstanceID: "backend", Controller: ctl,
		}); armed.TargetCount != 2 {
			t.Fatal(armed)
		}
		clock.Advance(55 * time.Second)
		job := m.claimDue(context.Background(), false)
		if job == nil || m.running != 1 || job.target.reservedTokens != 1 {
			t.Fatal("poison job did not reserve a real admission slot and budget")
		}
		job.ctx = panicDeadlineContext{job.ctx}
		m.Start()
		m.jobCh <- job
		synctest.Wait()
		reserved, spent, targets := epochBudgetSnapshot(m, "a")
		if reserved != 0 || spent != 0 || targets != 1 || m.running != 0 || m.Metrics().Events[metricRenewalJobPanic] != 1 {
			t.Fatalf("poison left reserved/spent/targets/running=%d/%d/%d/%d, events=%v", reserved, spent, targets, m.running, m.Metrics().Events)
		}
		clock.Advance(4 * time.Minute)
		m.signalWake()
		synctest.Wait()
		if ctl.calls.Load() != 1 || m.Metrics().Events["renewed"] != 1 {
			t.Fatal("the same worker did not complete its next valid job")
		}
		if err := m.Quiesce(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

//nolint:paralleltest // synctest owns the clock and goroutines in the bubble
func TestManagerQuiesceJoinsRenewalThatPanickedAfterCancellation(t *testing.T) {
	if keepwarmPanicSubprocess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)
		clock := &testClock{now: now}
		started, canceled, allowPanic := make(chan struct{}), make(chan struct{}), make(chan struct{})
		recorder := &releaseRecorder{}
		ctl := &scriptedController{
			renew: func(ctx context.Context, _ promptcache.RenewRequest) (promptcache.RenewResponse, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-allowPanic
				panic("private-cancellation-panic")
			},
			release: recorder.release,
		}
		m, err := NewManager(DefaultConfig(), clock, Hooks{})
		if err != nil {
			t.Fatal(err)
		}
		if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
			t.Fatal(armed)
		}
		clock.Advance(55 * time.Second)
		m.Start()
		<-started
		done := make(chan error, 1)
		go func() { done <- m.Quiesce(t.Context()) }()
		<-canceled
		synctest.Wait()
		select {
		case err := <-done:
			close(allowPanic)
			t.Fatalf("Quiesce returned while the renewal still owned its slot: %v", err)
		default:
		}
		close(allowPanic)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if events := m.Metrics().Events; events[metricRenewPanic] != 1 || events["stale_result"] != 1 {
			t.Fatalf("events = %v, want the canceled renewal contained and fenced stale", events)
		}
		if m.ActiveEpochCount() != 0 || m.running != 0 || recorder.count(promptcache.Handle("opaque")) != 1 {
			t.Fatal("Quiesce did not join and settle the canceled renewal")
		}
	})
}

type panicUnwrapError struct{}

func (panicUnwrapError) Error() string { return "provider failed" }

func (panicUnwrapError) Unwrap() error { panic("private-unwrap-panic") }

func TestManagerDoesNotUnwrapProviderErrors(t *testing.T) {
	t.Parallel()
	if keepwarmPanicSubprocess(t) {
		return
	}
	now := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	cfg := DefaultConfig()
	cfg.MaxProviderTokensPerIdleEpoch = new(int64(10))
	delivered := make(chan RenewalRecord, 1)
	m, err := NewManager(cfg, clock, Hooks{Accounting: func(_ context.Context, record RenewalRecord) error {
		delivered <- record
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	releases := make(chan string, 2)
	ctl := &scriptedController{
		renew: func(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
			resp := renewedResponse(now, "bad", promptcache.Handle("opaque"))
			resp.Accounting = panicTestAccountingEvidence()
			return resp, panicUnwrapError{}
		},
		release: func(_ context.Context, req promptcache.ReleaseRequest) error {
			releases <- string(req.Handle)
			return panicUnwrapError{}
		},
	}
	bad := regressionObservation(now, "bad", time.Minute)
	later := regressionObservation(now, "later", 5*time.Minute)
	later.Handle = promptcache.Handle("later")
	if armed := m.ArmFromCommittedTurn(ArmInput{
		ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
		Observations: []promptcache.Observation{bad, later}, BackendInstanceID: "backend", Controller: ctl,
	}); armed.TargetCount != 2 {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(t.Context())
	m.renewWG.Wait()
	select {
	case got := <-delivered:
		if got.OperationID == "" || got.Accounting == nil || *got.Accounting.TotalTokens != 4 {
			t.Fatalf("accounting record = %+v, want incurred evidence", got)
		}
	default:
		t.Error("provider error prevented accounting delivery")
	}
	reserved, spent, targets := epochBudgetSnapshot(m, "a")
	if reserved != 0 || spent != 4 || targets != 1 || m.running != 0 {
		t.Errorf("reserved/spent/targets/running=%d/%d/%d/%d, want 0/4/1/0", reserved, spent, targets, m.running)
	}
	m.BeginForegroundTurn("a")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.Quiesce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(releases) != 2 || <-releases != "opaque" || <-releases != "later" {
		t.Fatal("release queue did not drain both handles in order")
	}
	events := m.Metrics().Events
	if events[metricReleasePanic] != 0 || events[metricRenewPanic] != 0 || events[metricRenewalJobPanic] != 0 {
		t.Fatalf("provider errors were classified as panics: %v", events)
	}
}

func TestManagerRunDueStopsAfterAdmissionPanic(t *testing.T) {
	t.Parallel()
	if keepwarmPanicSubprocess(t) {
		return
	}
	now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	clock := &panicOnceClock{now: now}
	ctl := &testController{}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	clock.arm(nil)
	m.RunDue(t.Context())
	m.renewWG.Wait()
	if m.running != 0 || m.Metrics().Events[metricSchedulerPanic] != 1 || m.Metrics().Events["renewed"] != 0 {
		t.Fatalf("RunDue did not stop cleanly: running=%d events=%v", m.running, m.Metrics().Events)
	}
	m.RunDue(t.Context())
	m.renewWG.Wait()
	if m.Metrics().Events["renewed"] != 1 {
		t.Fatal("next dispatch could not renew the intact target")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := m.Quiesce(ctx); err != nil {
		t.Fatal(err)
	}
}

type panicDoneContext struct{ context.Context }

func (panicDoneContext) Done() <-chan struct{} { panic("synthetic context panic") }

func TestManagerRunDuePreservesDueTargetWhenContextPanics(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &testController{}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Quiesce(context.Background()) })
	if armed := armTestTarget(t, m, ctl, regressionObservation(now, "target", time.Minute)); !armed.Armed {
		t.Fatal(armed)
	}
	clock.Advance(55 * time.Second)
	m.RunDue(panicDoneContext{t.Context()})
	if m.Metrics().Events[metricSchedulerPanic] != 1 || ctl.calls.Load() != 0 {
		t.Fatal("claim setup panic was not contained before renewal")
	}
	m.RunDue(t.Context())
	m.renewWG.Wait()
	if ctl.calls.Load() != 1 {
		t.Fatal("healthy dispatch could not claim the original due target")
	}
}

func keepwarmPanicSubprocess(t *testing.T) bool {
	t.Helper()
	const key = "AIP_TEST_KEEPWARM_PANIC"
	if os.Getenv(key) == t.Name() {
		return false
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), key+"="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("panic isolation subprocess: %v\n%s", err, out)
	}
	return true
}
