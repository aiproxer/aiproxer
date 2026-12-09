package runtimehost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// Manager is the production generation publication and acquire surface (req 5.2-5.4, 10, 15).
// Manager also owns post-publish retirement scheduling (task 7.3): it fires
// one bounded background retirement per replaced generation, bounded by the
// finite retained-generation budget — never an unbounded worker map/pool.
type Manager struct {
	instanceID      string
	active          atomic.Pointer[Generation]
	nextID          atomic.Int64
	maxRetained     int
	mu              sync.Mutex
	retained        []*Generation
	clock           *ManualClock
	afterRetainHook atomic.Value // func(*Generation)
	shuttingDown    atomic.Bool

	publicationGate  *semaphore.Weighted
	acceptance       PublicationAcceptance
	pending          *publicationReservation // under mu; owns the publication permit
	resolutionGate   *semaphore.Weighted
	checkPublication func(context.Context, PublishedRequestPlane) error

	policyMu      sync.Mutex
	cleanupPolicy CleanupPolicy
	observer      *ReloadObserver
}

// NewManager constructs a manager with a finite retained-generation budget (req 10.8).
// clock may be nil. A cryptographically random opaque instance ID is assigned once
// for this manager/process incarnation (task 3.6).
func NewManager(maxRetained int, clock *ManualClock) *Manager {
	return NewManagerWithInstanceID(maxRetained, clock, newRuntimeInstanceID())
}

// NewGuardedManager coordinates publication validation with acceptance.
func NewGuardedManager(maxRetained int, check func(context.Context, PublishedRequestPlane) error, acceptance PublicationAcceptance) *Manager {
	m := NewManager(maxRetained, nil)
	m.checkPublication = check
	m.acceptance = acceptance
	return m
}

// WithActivePublication runs a durable admission against the active plane
// while publication is excluded. The callback may not attempt publication.
func (m *Manager) WithActivePublication(ctx context.Context, run func(PublishedRequestPlane) error) error {
	if err := m.publicationGate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer m.publicationGate.Release(1)
	lease, ok := m.Acquire()
	if !ok {
		return run(nil)
	}
	defer lease.Release()
	return run(lease.RequestPlane())
}

// NewManagerWithInstanceID is the deterministic constructor/test seam for a fixed
// opaque runtime instance identity. Empty instanceID falls back to a random one.
func NewManagerWithInstanceID(maxRetained int, clock *ManualClock, instanceID string) *Manager {
	if maxRetained < 0 {
		maxRetained = 0
	}
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" {
		instanceID = newRuntimeInstanceID()
	}
	return &Manager{
		maxRetained: maxRetained, clock: clock, instanceID: instanceID,
		publicationGate: semaphore.NewWeighted(1), resolutionGate: semaphore.NewWeighted(1),
	}
}

// InstanceID returns the opaque process/manager incarnation identity.
func (m *Manager) InstanceID() string {
	if m == nil {
		return ""
	}
	return m.instanceID
}

func newRuntimeInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Extremely unlikely; still produce a non-empty collision-resistant-ish id.
		return hex.EncodeToString([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b[:])
}

// Prepare creates a prepared candidate with no generation-owned payload.
func (m *Manager) Prepare(label string) *Generation {
	return newGeneration(label, GenPrepared, nil)
}

// PrepareOwned creates a prepared candidate bound to generation-owned resources.
func (m *Manager) PrepareOwned(label string, owned OwnedCloser) *Generation {
	return newGeneration(label, GenPrepared, owned)
}

// PrepareRequestPlane creates a prepared candidate bound to an immutable
// request-plane publisher (owned close + Handler).
func (m *Manager) PrepareRequestPlane(label string, plane PublishedRequestPlane) *Generation {
	return newGenerationWithRequestPlane(label, GenPrepared, plane)
}

// BeginPrepare creates a preparing candidate (MarkPrepared before Publish).
func (m *Manager) BeginPrepare(label string, owned OwnedCloser) *Generation {
	return newGeneration(label, GenPreparing, owned)
}

// BeginPrepareRequestPlane creates a preparing candidate bound to an immutable
// request-plane publisher (MarkPrepared before Publish).
func (m *Manager) BeginPrepareRequestPlane(label string, plane PublishedRequestPlane) *Generation {
	return newGenerationWithRequestPlane(label, GenPreparing, plane)
}

// Active returns the current active generation pointer (may be nil).
func (m *Manager) Active() *Generation { return m.active.Load() }

// RetainedCount returns how many retired generations occupy the retention budget.
func (m *Manager) RetainedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.retained)
}

// HasOpenGenerations reports whether any active or retained generation is still
// non-closed. Used by process shutdown to avoid closing ProcessServices while a
// generation pin/lease remains (req 13.x).
func (m *Manager) HasOpenGenerations() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending != nil {
		return true
	}
	if g := m.active.Load(); g != nil && g.Lifecycle() != GenClosed {
		return true
	}
	for _, g := range m.retained {
		if g != nil && !g.cleanupComplete() {
			return true
		}
	}
	return false
}

// GenerationByID returns an active or retained generation with the given id, or nil.
// Used by terminal-work generation-bound provider resolution (task 3.6).
func (m *Manager) GenerationByID(id int64) *Generation {
	return m.GenerationByIdentity(m.instanceID, id)
}

// GenerationByIdentity returns an open generation only when both the manager
// instance ID and numeric generation ID match exactly (task 3.6 restart safety).
func (m *Manager) GenerationByIdentity(instanceID string, id int64) *Generation {
	if m == nil || id <= 0 {
		return nil
	}
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" || instanceID != m.instanceID {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.active.Load(); g != nil && g.ID() == id && g.Lifecycle() != GenClosed {
		return g
	}
	for _, g := range m.retained {
		if g != nil && g.ID() == id && g.Lifecycle() != GenClosed {
			return g
		}
	}
	return nil
}

// ClockNow returns the manager clock instant, or zero if unset.
func (m *Manager) ClockNow() time.Time {
	if m.clock == nil {
		return time.Time{}
	}
	return m.clock.Now()
}

// SetAfterRetainHook installs a barrier hook between tryRetain and pointer recheck.
func (m *Manager) SetAfterRetainHook(fn func(*Generation)) {
	if fn == nil {
		m.afterRetainHook.Store((func(*Generation))(nil))
		return
	}
	m.afterRetainHook.Store(fn)
}

// Acquire loads the active generation with retain and pointer recheck (req 5.3-5.4, 10.2, 15.1).
func (m *Manager) Acquire() (*Lease, bool) {
	if m == nil || m.shuttingDown.Load() {
		return nil, false
	}
	for {
		if m.shuttingDown.Load() {
			return nil, false
		}
		g := m.active.Load()
		if g == nil {
			return nil, false
		}
		if !g.tryRetain() {
			if m.active.Load() == g {
				return nil, false
			}
			continue
		}
		if v := m.afterRetainHook.Load(); v != nil {
			if hook, ok := v.(func(*Generation)); ok && hook != nil {
				hook(g)
			}
		}
		if !m.shuttingDown.Load() && m.active.Load() == g {
			return &Lease{gen: g}, true
		}
		g.releaseRef()
		if m.shuttingDown.Load() {
			return nil, false
		}
	}
}

// Publish atomically swaps the active pointer after budget reservation (req 5.2, 5.9, 15.4).
// Retention rejection and host-shutdown rejection roll back the unpublished candidate
// exactly once after releasing Manager.mu so closers may re-enter status paths (req 10.9).
func (m *Manager) Publish(candidate *Generation) error {
	return m.PublishContext(context.Background(), candidate)
}

// PublishContext publishes a generation with the given validation context.
// ErrPublicationUnknown transfers candidate ownership to Manager; callers must
// resolve or terminally close the reservation rather than discard the candidate.
func (m *Manager) PublishContext(ctx context.Context, candidate *Generation) error {
	postSwap, pending, err := m.commitPublish(ctx, candidate, nil)
	if pending != nil {
		pending.handoff(nil)
		return err
	}
	if err != nil {
		return err
	}
	postSwap.run()
	return nil
}

// commitPublish owns the prepared candidate and source completion from entry.
// Once reserved, settlement completes both before releasing publication exclusion.
func (m *Manager) commitPublish(ctx context.Context, candidate *Generation, finish func(PublicationOutcome)) (_ *publishPostSwap, _ *publicationReservation, err error) {
	transferred := false
	defer func() {
		if transferred {
			return
		}
		if candidate != nil && (err == ErrHostShuttingDown || err == ErrRetentionBlocked || candidate.Lifecycle() == GenPrepared) {
			if cleanupErr := m.discardCandidate(candidate); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
		if finish != nil {
			finish(PublicationRolledBack)
		}
	}()
	if candidate == nil {
		return nil, nil, ErrNotPrepared
	}
	if err := m.publicationGate.Acquire(ctx, 1); err != nil {
		return nil, nil, err
	}
	defer func() {
		if !transferred {
			m.publicationGate.Release(1)
		}
	}()
	if m.checkPublication != nil && candidate.Lifecycle() == GenPrepared {
		if err := m.checkPublication(ctx, candidate.RequestPlane()); err != nil {
			return nil, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var request PublicationRequest
	if m.acceptance != nil {
		request.OperationID = newRuntimeInstanceID()
	}
	m.mu.Lock()
	if m.shuttingDown.Load() {
		m.mu.Unlock()
		return nil, nil, ErrHostShuttingDown
	}
	if candidate.Lifecycle() != GenPrepared {
		m.mu.Unlock()
		if candidate.Lifecycle() >= GenActive && candidate.Lifecycle() <= GenClosed {
			return nil, nil, ErrAlreadyPublished
		}
		return nil, nil, ErrNotPrepared
	}
	if len(m.retained) >= m.maxRetained && m.active.Load() != nil {
		m.mu.Unlock()
		return nil, nil, ErrRetentionBlocked
	}
	if err := candidate.reservePublication(); err != nil {
		m.mu.Unlock()
		return nil, nil, err
	}
	request.Plane = candidate.RequestPlane()
	p := &publicationReservation{
		request:   request,
		candidate: candidate, finish: finish, ready: make(chan struct{}),
	}
	m.pending = p
	m.mu.Unlock()
	transferred = true
	receipt := PublicationReceipt{Outcome: PublicationCommitted}
	if m.acceptance != nil {
		receipt.Outcome = PublicationUnknown
		err = safety.Call(safety.BoundaryWorker, "publication_acceptance", func() error {
			var acceptErr error
			receipt, acceptErr = m.acceptance.Accept(ctx, p.request)
			return acceptErr
		})
	}
	if receipt.Outcome != PublicationCommitted && receipt.Outcome != PublicationRolledBack {
		return nil, p, errors.Join(ErrPublicationUnknown, err)
	}
	defer close(p.ready)
	post, cleanupErr := m.settlePublication(p, receipt)
	if receipt.Outcome == PublicationRolledBack {
		return nil, nil, errors.Join(ErrPublicationUnavailable, err, cleanupErr)
	}
	return post, nil, nil
}

func (m *Manager) discardCandidate(g *Generation) error {
	err := g.Discard()
	if err == nil || err == ErrAlreadyClosed {
		return nil
	}
	m.mu.Lock()
	if g.Lifecycle() == GenFailed && !slices.Contains(m.retained, g) {
		m.retained = append(m.retained, g)
	}
	m.mu.Unlock()
	_, observer := m.retirementDeps()
	if observer != nil {
		observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
	}
	return err
}

func (m *Manager) retryDiscardedCandidates(ctx context.Context) error {
	var out error
	retried := false
	for _, g := range m.SnapshotRetained() {
		if g.Lifecycle() == GenFailed {
			retried = true
			_, err := m.RetireGeneration(ctx, g)
			if err != ErrAlreadyClosed {
				out = errors.Join(out, err)
			}
		}
	}
	if retried {
		m.SweepClosed()
	}
	return out
}

type publishPostSwap struct {
	once        sync.Once
	manager     *Manager
	prior       *Generation
	candidate   *Generation
	afterCommit func()
}

func (p *publishPostSwap) run() {
	if p == nil || p.manager == nil || p.candidate == nil {
		return
	}
	p.once.Do(func() {
		if p.prior != nil {
			go p.manager.scheduleRetire(p.prior)
		}
		// After the active swap so compile/compose failures cannot start work.
		_, observer := p.manager.retirementDeps()
		startPublishedWork(p.candidate, observer)
		if p.afterCommit != nil {
			if err := safety.Call(safety.BoundaryWorker, "publication_diagnostics", func() error {
				p.afterCommit()
				return nil
			}); err != nil && observer != nil {
				observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
			}
		}
	})
}

func startPublishedWork(candidate *Generation, observer *ReloadObserver) {
	if candidate == nil {
		return
	}
	failed := false
	func() {
		defer func() {
			if recover() != nil {
				failed = true
			}
		}()
		starter, ok := candidate.RequestPlane().(PublishedWorkStarter)
		if !ok || starter == nil {
			return
		}
		if starter.StartPublished(context.Background()) != nil {
			failed = true
		}
	}()
	if failed && observer != nil {
		observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
	}
}

// SweepClosed drops closed generations from the retained budget set.
func (m *Manager) SweepClosed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retained = slices.DeleteFunc(m.retained, (*Generation).cleanupComplete)
}

// SetCleanupPolicy installs the post-drain cleanup retry budget used by both
// automatic post-publish retirement scheduling and RetireGeneration. Nil-safe.
func (m *Manager) SetCleanupPolicy(p CleanupPolicy) {
	if m == nil {
		return
	}
	m.policyMu.Lock()
	m.cleanupPolicy = p
	m.policyMu.Unlock()
}

// SetLifecycleObserver attaches optional reload lifecycle telemetry
// (quiesce/cleanup spans) used by retirement. Nil-safe.
func (m *Manager) SetLifecycleObserver(obs *ReloadObserver) {
	if m == nil {
		return
	}
	m.policyMu.Lock()
	m.observer = obs
	m.policyMu.Unlock()
}

func (m *Manager) HasLifecycleObserver() bool {
	if m == nil {
		return false
	}
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	return m.observer != nil
}

func (m *Manager) retirementDeps() (CleanupPolicy, *ReloadObserver) {
	if m == nil {
		return CleanupPolicy{}, nil
	}
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	return m.cleanupPolicy, m.observer
}

// RetireGeneration synchronously drives one generation's quiesce → drain →
// close cycle using the manager's cleanup policy/observer, deriving the
// QuiesceCloser solely from the generation (never an external collaborator).
// It is the sync retry/wait counterpart to automatic post-publish scheduling:
// callers may retry an exhausted-cleanup generation, wait for a specific
// generation's retirement to finish, or drive retirement during shutdown.
// Concurrent calls for the same generation are serialized by that
// generation's own context-aware retirement admission; unrelated generations
// retire independently.
func (m *Manager) RetireGeneration(ctx context.Context, g *Generation) (RetirementStatus, error) {
	if m == nil || g == nil {
		return RetirementStatus{}, nil
	}
	policy, observer := m.retirementDeps()
	return retireGeneration(ctx, g, policy, observer, true, nil)
}

// scheduleRetire is the one-goroutine-per-replaced-generation background
// retirement launched by Publish. It never blocks Publish and is bounded by
// the finite retained-generation budget (no unbounded worker map/pool).
// Async retirement quiesces then either closes immediately (already drained)
// or arms a post-drain close — it must not park in select-on-Drained, so a
// pinned prior generation cannot leak a long-lived retirement goroutine.
func (m *Manager) scheduleRetire(g *Generation) {
	if m == nil || g == nil {
		return
	}
	policy, observer := m.retirementDeps()
	_, _ = retireGeneration(context.Background(), g, policy, observer, false, m.SweepClosed)
}
