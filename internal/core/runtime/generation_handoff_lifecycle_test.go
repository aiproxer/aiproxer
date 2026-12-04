package runtime

// The publisher retires a generation once nothing can still reach it. A request
// binds its executable generation for the request lifetime, so the live
// reference must be released exactly once when the request stops needing it: on
// direct settlement/release, and also when the remaining work has safely moved
// to durable terminal recovery. Otherwise every recoverable settlement failure
// leaks a live reference and the generation can never be pruned.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/runtimegen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func TestRequestAuthority_AmbiguousHandoffRetiresAfterReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withLease    bool
		promoteError bool
		commit       bool
		replay       bool
	}{
		{name: "provider append"},
		{name: "provider and lease set append", withLease: true},
		{name: "promotion acknowledgement lost", promoteError: true, commit: true},
		{name: "promotion did not commit", promoteError: true},
		{name: "replay lookup failed with existing owner", replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &generationHandoffProvider{countingSettleProvider: countingSettleProvider{
				id: "quota", settleErr: errors.New("settlement unavailable"),
			}}
			var lease *generationHandoffLease
			if tc.withLease {
				lease = &generationHandoffLease{setID: "lease-set", releaseErr: errors.New("lease release unavailable")}
			}
			f := newGenerationHandoffFixture(t, provider, lease)
			allowProvider := make(chan struct{})
			allowLease := make(chan struct{})
			unblockProvider := sync.OnceFunc(func() { close(allowProvider) })
			unblockLease := sync.OnceFunc(func() { close(allowLease) })
			var attempted sync.Map
			var appendCalls atomic.Int32
			if tc.promoteError || tc.replay {
				if tc.replay {
					st := requestAuthorityFrom(f.ctx)
					err := f.intents.AcceptSettleFailure(f.ctx, terminalworkapp.SettleFailureInput{
						RequestID: st.RequestID, AttemptID: st.AttemptID, TraceID: st.TraceID,
						ProviderID: "quota", Handles: []string{"quota-h"}, Versions: boundVersionsForProvider(st, "quota"),
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				f.store.beforeAppend = func(context.Context, terminalwork.WorkRecord) error {
					appendCalls.Add(1)
					return nil
				}
				if tc.promoteError {
					var tried atomic.Bool
					f.store.promote = func(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
						if !tried.Swap(true) {
							if tc.commit {
								if err := f.store.MemoryStore.PromotePending(ctx, cmd); err != nil {
									return err
								}
							}
							return errors.New("promotion response lost")
						}
						return f.store.MemoryStore.PromotePending(ctx, cmd)
					}
				}
				var lookedUp atomic.Bool
				f.store.lookup = func(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
					if !lookedUp.Swap(true) {
						return terminalwork.WorkRecord{}, false, errors.New("immediate lookup unavailable")
					}
					if err := waitForHandoffTestGate(ctx, allowProvider); err != nil {
						return terminalwork.WorkRecord{}, false, err
					}
					return f.store.MemoryStore.LookupIntent(ctx, workID)
				}
			} else {
				f.store.beforeAppend = func(ctx context.Context, rec terminalwork.WorkRecord) error {
					if _, tried := attempted.LoadOrStore(rec.WorkID, true); !tried {
						return errors.New("append response lost")
					}
					if rec.Kind == sdk.WorkKindReleaseLeaseSet {
						return waitForHandoffTestGate(ctx, allowLease)
					}
					return waitForHandoffTestGate(ctx, allowProvider)
				}
			}
			binder := publisherPendingBinder{pub: f.pub}
			reconciler, err := terminalworkapp.NewAmbiguousAppendReconciler(f.store, terminalworkapp.AmbiguousAppendReconcilerConfig{
				Pins: f.pins, ExecutablePending: binder,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := reconciler.Start(); err != nil {
				t.Fatal(err)
			}
			shutdown := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := reconciler.Shutdown(ctx); err != nil {
					t.Errorf("shutdown reconciler: %v", err)
				}
			}
			t.Cleanup(func() {
				unblockProvider()
				unblockLease()
				shutdown()
			})
			f.ex.TerminalWork = terminalworkapp.NewIntentService(f.store, terminalworkapp.IntentServiceConfig{
				Clock: f.clock, Pins: f.pins, ExecutablePending: binder, AmbiguousHandoff: reconciler,
			})
			settleErr := f.ex.settleRequestAuthority(f.ctx, nil)
			f.publish(t)
			if f.gen.LiveRefs() != 1 || f.pub.CanRemoveProvider("quota") {
				t.Fatal("unresolved ambiguity must retain the live binding")
			}
			if tc.commit {
				f.recover(t)
				if f.gen.LiveRefs() != 1 || f.gen.PendingWorkCount() != 0 {
					t.Fatal("processor completion before reconciliation must leave the live binding intact")
				}
			}
			if lease != nil {
				lease.setReleaseErr(nil)
			}
			unblockProvider()
			unblockLease()
			shutdown()
			if (tc.promoteError || tc.replay) && appendCalls.Load() != 1 {
				t.Fatalf("reconciler re-appended a known durable intent: %d total appends", appendCalls.Load())
			}
			wantPending := 1
			if tc.withLease {
				wantPending++
			}
			if tc.commit {
				wantPending = 0
			}
			reconciledPending := f.gen.PendingWorkCount()
			if !tc.commit {
				f.recover(t)
			}
			f.publish(t)
			if f.gen.LiveRefs() != 0 || f.gen.PendingWorkCount() != 0 || f.pub.LookupExecutable(f.gen.ID) != nil || !f.pub.CanRemoveProvider("quota") {
				t.Fatalf("recovered generation did not retire: live=%d pending=%d", f.gen.LiveRefs(), f.gen.PendingWorkCount())
			}
			if reconciledPending != wantPending {
				t.Fatalf("after reconciliation: pending=%d, want %d", reconciledPending, wantPending)
			}
			if !errors.Is(settleErr, terminalworkapp.ErrDurablePending) {
				t.Fatalf("settle = %v, want pending reconciliation", settleErr)
			}
		})
	}
}

func waitForHandoffTestGate(ctx context.Context, gate <-chan struct{}) error {
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// These regressions exercise the review findings through real admission and
// exact WorkID ownership: unrelated work, fast completion and replay, plus
// independent lease and reservation obligations.
func TestRequestAuthority_ExactGenerationHandoff(t *testing.T) {
	for _, mode := range []string{"unrelated work", "ambiguous append", "fast recovery", "terminal replay", "terminal replay without tracker"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			provider := &countingSettleProvider{id: "quota", settleErr: errors.New("settlement unavailable")}
			f := newGenerationHandoffFixture(t, provider, nil)
			if mode == "unrelated work" || mode == "ambiguous append" {
				if !f.pub.AddPendingWork(f.gen.ID, "other-request", "quota") {
					t.Fatal("seed unrelated pending work")
				}
			}
			if mode == "unrelated work" {
				f.intents.SetExecutablePending(nil)
			}
			if mode == "ambiguous append" {
				f.store.appendErr = errors.New("append response lost")
			}
			replay := mode == "terminal replay" || mode == "terminal replay without tracker"
			if mode == "fast recovery" || replay {
				f.store.afterPromote = func() { f.recover(t) }
			}
			if replay {
				st := requestAuthorityFrom(f.ctx)
				if err := f.intents.AcceptSettleFailure(ctx, terminalworkapp.SettleFailureInput{
					RequestID: st.RequestID, AttemptID: st.AttemptID, TraceID: st.TraceID,
					ProviderID: "quota", Handles: []string{"quota-h"}, Versions: boundVersionsForProvider(st, "quota"),
				}); err != nil {
					t.Fatal(err)
				}
				f.store.afterPromote = nil
			}
			if mode == "terminal replay without tracker" {
				f.ex.TerminalWork = terminalworkapp.NewIntentService(f.store, terminalworkapp.IntentServiceConfig{})
			}

			err := f.ex.settleRequestAuthority(f.ctx, nil)
			wantRefs := int64(0)
			if mode == "unrelated work" || mode == "ambiguous append" {
				wantRefs = 1
				if !errors.Is(err, terminalworkapp.ErrDurableIntentRejected) {
					t.Fatalf("unconfirmed handoff = %v, want rejection", err)
				}
				f.pub.ClearPendingWork(f.gen.ID, "other-request")
			} else if !errors.Is(err, terminalworkapp.ErrDurablePending) {
				t.Fatalf("settle = %v, want durable pending", err)
			}
			if mode == "ambiguous append" && f.store.ambiguousWorkID == "" {
				t.Fatal("ambiguous work did not reach the reconciler")
			}
			f.publish(t)
			if refs := f.gen.LiveRefs(); refs != wantRefs {
				t.Fatalf("live refs = %d, want %d", refs, wantRefs)
			}
			if got := f.pub.LookupExecutable(f.gen.ID); (got == f.gen) != (wantRefs != 0) {
				t.Fatalf("generation retained = %v, want %v", got == f.gen, wantRefs != 0)
			}
			if f.pub.CanRemoveProvider("quota") != (wantRefs == 0) {
				t.Fatalf("provider removal must reflect whether request ownership drained")
			}
		})
	}
}

func TestRequestAuthority_LeaseAndReservationHandoff(t *testing.T) {
	for _, mode := range []string{"lease set release failure", "lease set only accepted", "settlement failure"} {
		t.Run(mode, func(t *testing.T) {
			provider := &generationHandoffProvider{countingSettleProvider: countingSettleProvider{id: "quota"}}
			lease := &generationHandoffLease{setID: "lease-set"}
			if mode == "settlement failure" {
				provider.settleErr = errors.New("settlement unavailable")
			} else {
				provider.releaseErr = errors.New("reservation release unavailable")
			}
			lease.releaseErr = errors.New("lease release unavailable")
			f := newGenerationHandoffFixture(t, provider, lease)
			if mode == "lease set only accepted" {
				f.store.appendErr = errors.New("reservation append unavailable")
				f.store.rejectProvider = "quota"
			}
			if mode == "settlement failure" {
				lease.setBeforeRelease(func() {
					page, err := f.store.List(f.ctx, workstore.Query{States: []sdk.WorkState{sdk.WorkStatePending}, Limit: 10})
					if err != nil || len(page.Records) != 1 || page.Records[0].Kind != sdk.WorkKindSettleRequestProvider {
						t.Fatalf("lease released before provider handoff: %+v, %v", page, err)
					}
				})
			}
			st := requestAuthorityFrom(f.ctx)
			finish := f.ex.releaseRequestAuthority
			if mode == "settlement failure" {
				finish = func(ctx context.Context) error { return f.ex.settleRequestAuthority(ctx, nil) }
			}
			err := finish(f.ctx)
			if !errors.Is(err, terminalworkapp.ErrDurablePending) {
				t.Fatalf("terminal cleanup = %v, want durable pending", err)
			}
			if mode == "lease set only accepted" && !errors.Is(err, terminalworkapp.ErrDurableIntentRejected) {
				t.Fatalf("terminal cleanup = %v, want partial handoff", err)
			}
			if st.heartbeat != nil || lease.releasedCount() != 1 {
				t.Fatalf("heartbeat=%v, lease release calls=%d, want 1", st.heartbeat != nil, lease.releasedCount())
			}
			lease.setBeforeRelease(nil)
			if mode != "settlement failure" && provider.releaseCalls != 1 {
				t.Fatalf("reservation compensation calls = %d, want 1", provider.releaseCalls)
			}
			f.publish(t)
			if f.pub.LookupExecutable(f.gen.ID) != f.gen || f.pub.CanRemoveProvider("quota") {
				t.Fatal("outstanding reservation work must protect the generation and provider")
			}
			provider.releaseErr = nil
			lease.setReleaseErr(nil)
			f.recover(t)
			if mode == "lease set only accepted" {
				f.publish(t)
				if f.gen.LiveRefs() != 1 || f.pub.CanRemoveProvider("quota") {
					t.Fatal("recovery of one obligation must not hide an unresolved obligation")
				}
				if err := finish(f.ctx); err != nil && (mode != "lease set only accepted" || !errors.Is(err, terminalworkapp.ErrDurablePending)) {
					t.Fatalf("retry cleanup: %v", err)
				}
			}
			if lease.releasedCount() != 2 {
				t.Fatalf("lease releases including recovery/retry = %d, want 2", lease.releasedCount())
			}
			f.publish(t)
			if f.pub.LookupExecutable(f.gen.ID) != nil || !f.pub.CanRemoveProvider("quota") {
				t.Fatal("drained generation must retire and allow provider removal")
			}
		})
	}
}

func TestRequestAuthority_ConcurrencyNamedReservationUsesProviderRecovery(t *testing.T) {
	provider := &generationHandoffProvider{
		countingSettleProvider: countingSettleProvider{id: "concurrency"},
		releaseErr:             errors.New("reservation release unavailable"),
	}
	lease := &generationHandoffLease{}
	f := newGenerationHandoffFixture(t, provider, lease)
	recovery := StartIndividualLeaseRecovery(nil)
	t.Cleanup(func() { _ = recovery.Close() })
	f.ex.IndividualLeaseRecovery = recovery

	if err := f.ex.releaseRequestAuthority(f.ctx); !errors.Is(err, terminalworkapp.ErrDurablePending) {
		t.Fatalf("reservation release = %v, want durable provider handoff", err)
	}
	f.publish(t)
	if f.pub.LookupExecutable(f.gen.ID) != f.gen || f.pub.CanRemoveProvider("concurrency") {
		t.Fatal("outstanding reservation must protect the admitting generation")
	}
	provider.releaseErr = nil
	f.recover(t)
	if provider.releaseCalls != 2 || lease.releasedCount() != 2 {
		t.Fatalf("reservation releases = %d, lease releases = %d, want two each",
			provider.releaseCalls, lease.releasedCount())
	}
	f.publish(t)
	if f.pub.LookupExecutable(f.gen.ID) != nil {
		t.Fatal("generation must retire once its reservation is released")
	}
}

func TestRequestAuthority_IndividualLeaseRecoveryAfterTerminalization(t *testing.T) {
	for _, mode := range []string{"compensation release", "settlement expiry", "rejected provider handoff"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &generationHandoffProvider{countingSettleProvider: countingSettleProvider{id: "quota"}}
				providerErr := errors.New("provider unavailable")
				if mode == "settlement expiry" {
					provider.settleErr = providerErr
				} else {
					provider.releaseErr = providerErr
				}
				unavailable := errors.New("lease release unavailable")
				lease := &generationHandoffLease{releaseErr: unavailable}
				f := newGenerationHandoffFixture(t, provider, lease)
				recovery := StartIndividualLeaseRecovery(nil)
				t.Cleanup(func() {
					if err := recovery.Close(); err != nil {
						t.Errorf("close recovery: %v", err)
					}
				})
				f.ex.IndividualLeaseRecovery = recovery
				if mode == "rejected provider handoff" {
					f.store.rejectProvider = "quota"
					f.store.appendErr = errors.New("reservation append unavailable")
				}
				st := requestAuthorityFrom(f.ctx)
				finish := f.ex.releaseRequestAuthority
				if mode == "settlement expiry" {
					finish = func(ctx context.Context) error { return f.ex.settleRequestAuthority(ctx, nil) }
				}
				wantOwnership := terminalworkapp.ErrDurablePending
				if mode == "rejected provider handoff" {
					wantOwnership = terminalworkapp.ErrDurableIntentRejected
				}
				if err := finish(f.ctx); !errors.Is(err, unavailable) || !errors.Is(err, wantOwnership) {
					t.Fatalf("terminal cleanup = %v, want a lease error and %v", err, wantOwnership)
				}
				if st.heartbeat != nil || lease.releasedCount() != 2 {
					t.Fatalf("heartbeat=%v, lease release calls=%d, want 2", st.heartbeat != nil, lease.releasedCount())
				}
				f.publish(t)
				if mode != "rejected provider handoff" {
					provider.releaseErr = nil
					f.recover(t)
				}
				st.cancelRequest()
				lease.setQueryState(authority.LeaseStateActive, st.RequestID, time.Now().Add(-time.Second))
				synctest.Wait()
				time.Sleep(individualLeaseRetryInterval)
				synctest.Wait()
				f.publish(t)
				if lease.releasedCount() != 3 || f.gen.LiveRefs() != 1 || f.pub.CanRemoveProvider("quota") {
					t.Fatalf("unknown outcome lost ownership or repeated a completed release: calls=%d, refs=%d",
						lease.releasedCount(), f.gen.LiveRefs())
				}

				if mode == "settlement expiry" {
					lease.setQueryState(authority.LeaseStateExpired, st.RequestID, time.Now().Add(-time.Second))
				} else {
					lease.setReleaseErr(nil)
				}
				time.Sleep(individualLeaseRetryInterval)
				synctest.Wait()
				if lease.releasedCount() != 4 || len(recovery.pending) != 0 {
					t.Fatalf("only the failed lease should retry and drain: calls=%d, pending=%d", lease.releasedCount(), len(recovery.pending))
				}
				if mode == "rejected provider handoff" {
					if f.gen.LiveRefs() != 1 || f.pub.CanRemoveProvider("quota") {
						t.Fatal("lease recovery must not release the unresolved provider obligation")
					}
					return
				}
				if f.gen.LiveRefs() != 0 || f.gen.HasPendingOwnership() || !f.pub.CanRemoveProvider("quota") {
					t.Fatal("lease and provider ownership must drain without a second request callback")
				}
				f.publish(t)
				if f.pub.LookupExecutable(f.gen.ID) != nil {
					t.Fatal("the next publication must prune the drained generation")
				}
			})
		})
	}
}

type generationHandoffProvider struct {
	countingSettleProvider
	releaseErr   error
	releaseCalls int
}

func (p *generationHandoffProvider) ReleaseRequest(context.Context, authority.RequestRelease) error {
	p.releaseCalls++
	return p.releaseErr
}

// generationHandoffLease is shared between the test goroutine and the
// process-owned lease recovery worker: RecoverIndividualLease releases and then
// queries the same lease while the test asserts on and rewrites the fixture.
// Every mutable field is guarded by mu and only reached through its accessor, so
// the fixture itself carries no race.
type generationHandoffLease struct {
	remediatingSetConc
	mu            sync.Mutex
	setID         string
	releaseErr    error
	releaseCalls  int
	beforeRelease func()
	queryPage     authority.LeasePage
}

func (l *generationHandoffLease) QueryLeases(context.Context, authority.LeaseQuery) (authority.LeasePage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	page := l.queryPage
	// The caller keeps the returned page after the query returns, so it must own
	// its records rather than share the fixture's slice.
	page.Leases = append([]authority.LeaseRecord(nil), page.Leases...)
	return page, nil
}

// setReleaseErr changes the outcome the next release reports.
func (l *generationHandoffLease) setReleaseErr(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseErr = err
}

// setQueryState rewrites the single lease row the recovery worker queries.
// The row keeps the request identity so a terminal state confirms this lease.
func (l *generationHandoffLease) setQueryState(state authority.LeaseState, requestID string, expiresAt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.queryPage.Leases = []authority.LeaseRecord{{
		LeaseID: "lease", RequestID: requestID, State: state, ExpiresAt: expiresAt,
	}}
}

// setBeforeRelease installs the observation the next release runs first.
func (l *generationHandoffLease) setBeforeRelease(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.beforeRelease = fn
}

// releasedCount reports how many release attempts the fixture observed.
func (l *generationHandoffLease) releasedCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.releaseCalls
}

func (l *generationHandoffLease) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	decision := authority.LeaseDecision{
		Kind: authority.LeaseAllow, LeaseID: "lease", SetID: l.setID, Generation: 1,
		ExpiresAt: time.Now().Add(time.Hour), TTL: time.Hour, RenewBefore: time.Minute,
		FailureBehavior: authority.FailureFailClosed,
	}
	if l.setID == "" {
		decision.Leases = []authority.LeaseOccupancy{
			{LeaseID: "lease", ExpiresAt: decision.ExpiresAt, Generation: 1, RuleID: "legacy-a", TTL: decision.TTL},
			{LeaseID: "second-lease", ExpiresAt: decision.ExpiresAt, Generation: 1, RuleID: "legacy-b", TTL: decision.TTL},
		}
	}
	return decision, nil
}

func (l *generationHandoffLease) ReleaseLease(_ context.Context, in authority.LeaseRelease) error {
	l.mu.Lock()
	l.releaseCalls++
	beforeRelease, releaseErr := l.beforeRelease, l.releaseErr
	l.mu.Unlock()
	if beforeRelease != nil {
		beforeRelease()
	}
	if in.LeaseID == "second-lease" {
		return nil
	}
	return releaseErr
}

type generationHandoffStore struct {
	*workstore.MemoryStore
	appendErr       error
	rejectProvider  string
	afterPromote    func()
	ambiguousWorkID string
	beforeAppend    func(context.Context, terminalwork.WorkRecord) error
	promote         func(context.Context, terminalwork.PromotePendingCommand) error
	lookup          func(context.Context, string) (terminalwork.WorkRecord, bool, error)
}

func (s *generationHandoffStore) Take(_ context.Context, amb terminalworkapp.AmbiguousAppend) error {
	s.ambiguousWorkID = amb.WorkID
	return nil
}

func (s *generationHandoffStore) AppendIntentOutcome(ctx context.Context, rec terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
	if s.beforeAppend != nil {
		if err := s.beforeAppend(ctx, rec); err != nil {
			return terminalwork.AppendIntentOutcome{}, err
		}
	}
	if s.appendErr != nil && (s.rejectProvider == "" || s.rejectProvider == rec.ProviderID) {
		return terminalwork.AppendIntentOutcome{}, s.appendErr
	}
	return s.MemoryStore.AppendIntentOutcome(ctx, rec)
}

func (s *generationHandoffStore) PromotePending(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
	if s.promote != nil {
		return s.promote(ctx, cmd)
	}
	if err := s.MemoryStore.PromotePending(ctx, cmd); err != nil {
		return err
	}
	if s.afterPromote != nil {
		s.afterPromote()
	}
	return nil
}

func (s *generationHandoffStore) LookupIntent(ctx context.Context, workID string) (terminalwork.WorkRecord, bool, error) {
	if s.lookup != nil {
		return s.lookup(ctx, workID)
	}
	return s.MemoryStore.LookupIntent(ctx, workID)
}

type generationHandoffFixture struct {
	ctx     context.Context
	ex      *Executor
	pub     *snapshotgen.Publisher
	gen     *snapshotgen.ExecutableGeneration
	store   *generationHandoffStore
	pins    *terminalworkapp.GenerationPinTracker
	clock   func() time.Time
	intents *terminalworkapp.IntentService
	recover func(*testing.T)
	publish func(*testing.T)
}

func newGenerationHandoffFixture(t *testing.T, provider authority.RequestProvider, lease *generationHandoffLease) generationHandoffFixture {
	t.Helper()
	clock := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	memory, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "exact-handoff", Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	store := &generationHandoffStore{MemoryStore: memory}
	pins := terminalworkapp.NewGenerationPinTracker()
	pub := snapshotgen.NewPublisher()
	intents := terminalworkapp.NewIntentService(store, terminalworkapp.IntentServiceConfig{
		Clock: func() time.Time { return clock }, Pins: pins, ExecutablePending: publisherPendingBinder{pub: pub},
		AmbiguousHandoff: store,
	})
	gen := compileRecoverableGeneration(t, "exact-handoff-g1", provider)
	if lease != nil {
		gen.RequestCoord.Concurrency = lease
	}
	if _, err := pub.PublishExecutable(gen); err != nil {
		t.Fatal(err)
	}
	ex := &Executor{AccountingRuntime: AccountingRuntime{TerminalWork: intents, SnapshotGeneration: pub}}
	ctx, err := ex.admitRequestAuthorityOnce(t.Context(), "exact-request", "a-1", "trace", scope.PrincipalScopeView{})
	if err != nil {
		t.Fatal(err)
	}
	reg := terminalworkapp.NewRegistry()
	effect, err := terminalworkapp.NewAuthorityRequestEffectProvider(terminalworkapp.AuthorityRequestEffectConfig{
		ProviderID: gen.RequestRegistrations[0].Descriptor.ID, Provider: provider, Version: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(effect); err != nil {
		t.Fatal(err)
	}
	if lease != nil && lease.setID != "" {
		effect, err := terminalworkapp.NewLeaseSetEffectProvider(terminalworkapp.LeaseSetEffectConfig{Provider: lease})
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(effect); err != nil {
			t.Fatal(err)
		}
	}
	proc, err := terminalworkapp.NewProcessor(store, reg, terminalworkapp.Config{
		OwnerID: "recovery", ClaimTTL: time.Minute, ClaimLimit: 10, Clock: phase45Clock{t: clock},
		GenerationPins: pins,
	})
	if err != nil {
		t.Fatal(err)
	}
	return generationHandoffFixture{
		ctx: ctx, ex: ex, pub: pub, gen: gen, store: store, intents: intents, pins: pins, clock: func() time.Time { return clock },
		recover: func(t *testing.T) {
			t.Helper()
			switch p := provider.(type) {
			case *countingSettleProvider:
				liveErr := p.settleErr
				p.settleErr = nil
				defer func() { p.settleErr = liveErr }()
			case *generationHandoffProvider:
				p.settleErr = nil
			}
			if err := proc.ProcessDue(ctx); err != nil {
				t.Fatal(err)
			}
			page, err := store.List(ctx, workstore.Query{States: []sdk.WorkState{sdk.WorkStateCompleted}, Limit: 10})
			if err != nil || len(page.Records) == 0 {
				t.Fatalf("recovery did not complete work: %+v, %v", page, err)
			}
		},
		publish: func(t *testing.T) {
			t.Helper()
			if _, err := pub.PublishExecutable(compileRecoverableGeneration(t, "exact-handoff-next", provider)); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// publisherPendingBinder mirrors the production snapshot binder: accepted
// durable work keeps its executable generation resolvable until it drains.
type publisherPendingBinder struct {
	pub *snapshotgen.Publisher
}

func (b publisherPendingBinder) Bind(workID string, versions terminalwork.BoundVersions) (func(), bool) {
	if b.pub == nil {
		return nil, false
	}
	gid, err := strconv.ParseInt(strings.TrimSpace(versions.ExecutableGenerationID()), 10, 64)
	if err != nil || gid <= 0 || strings.TrimSpace(workID) == "" {
		return nil, false
	}
	if !b.pub.AddPendingWork(gid, workID, versions.ProviderID) {
		return nil, false
	}
	return func() { b.pub.ClearPendingWork(gid, workID) }, true
}

// selectiveFailIntentStore rejects durable accepts for one provider so a partial
// handoff can be exercised deterministically.
type selectiveFailIntentStore struct {
	*workstore.MemoryStore
	failProvider string
	err          error
}

func (s *selectiveFailIntentStore) AppendIntentOutcome(ctx context.Context, rec terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
	if s.err != nil && strings.TrimSpace(rec.ProviderID) == s.failProvider {
		return terminalwork.AppendIntentOutcome{}, s.err
	}
	return s.MemoryStore.AppendIntentOutcome(ctx, rec)
}

func compileRecoverableGeneration(t *testing.T, version string, providers ...authority.RequestProvider) *snapshotgen.ExecutableGeneration {
	t.Helper()
	regs := make([]authority.RequestRegistration, 0, len(providers))
	for i, prov := range providers {
		id := "quota"
		if len(providers) > 1 {
			id = "quota-" + strconv.Itoa(i)
		} else if named, ok := prov.(interface{ ProviderID() string }); ok {
			id = named.ProviderID()
		}
		regs = append(regs, authority.RequestRegistration{
			Descriptor: authority.ProviderDescriptor{
				ID: id, Kind: authority.ProviderKindAuthority,
				Postures: []authority.StagePosture{{
					Stage: authority.StageRequestAdmit, Strength: authority.StrengthRequired,
					FailureBehavior: authority.FailureFailClosed,
				}},
			},
			Priority: authority.RequestPriorityQuotaBudgetRate,
			Provider: prov,
		})
	}
	gen, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID: "static", Version: version, State: economics.SnapshotReady,
		RequestRegistrations: regs,
	})
	if err != nil {
		t.Fatalf("compile %s: %v", version, err)
	}
	return gen
}

// TestRequestAuthority_DurableHandoffReleasesLiveGenerationUntilRecoveryDrains
// walks the production lifecycle: admit, recoverable settle failure with durable
// handoff, terminal recovery, then publication. The generation must become
// prunable once recovery clears its pending WorkID ownership, and provider
// removal must stay truthful throughout.
func TestRequestAuthority_DurableHandoffReleasesLiveGenerationUntilRecoveryDrains(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "gen-handoff-lifecycle",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	pub := snapshotgen.NewPublisher()
	intents := terminalworkapp.NewIntentService(store, terminalworkapp.IntentServiceConfig{
		Clock:             func() time.Time { return clock },
		Pins:              terminalworkapp.NewGenerationPinTracker(),
		ExecutablePending: publisherPendingBinder{pub: pub},
	})
	prov := &countingSettleProvider{id: "quota", settleErr: errors.New("authority outage")}
	g1 := compileRecoverableGeneration(t, "handoff-g1", prov)
	if _, err := pub.PublishExecutable(g1); err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	ex := &Executor{AccountingRuntime: AccountingRuntime{
		TerminalWork:       intents,
		SnapshotGeneration: pub,
	}}

	ctx, err := ex.admitRequestAuthorityOnce(context.Background(), "req-handoff", "a-1", "trace-handoff", scope.PrincipalScopeView{})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	st := requestAuthorityFrom(ctx)
	if st == nil || st.ExecutableGen != g1 {
		t.Fatalf("request must bind the active generation, got %+v", st)
	}
	if got := g1.LiveRefs(); got != 1 {
		t.Fatalf("live refs after admit = %d, want 1", got)
	}

	if err := ex.settleRequestAuthority(ctx, nil); !errors.Is(err, terminalworkapp.ErrDurablePending) {
		t.Fatalf("settle got %v want ErrDurablePending", err)
	}
	if got := g1.LiveRefs(); got != 0 {
		t.Fatalf("durable handoff must release the live reference exactly once; live refs=%d want 0", got)
	}
	if !g1.HasPendingOwnership() {
		t.Fatal("recovery owner must hold pending WorkID ownership on the bound generation")
	}
	if pub.LookupExecutable(g1.ID) != g1 {
		t.Fatal("generation with pending recovery work must stay resolvable")
	}
	if pub.CanRemoveProvider("quota") {
		t.Fatal("pending recovery work must block provider removal")
	}

	if _, err := pub.PublishExecutable(compileRecoverableGeneration(t, "handoff-g2", prov)); err != nil {
		t.Fatalf("publish g2: %v", err)
	}
	if pub.LookupExecutable(g1.ID) != g1 {
		t.Fatal("pending recovery work must survive a publication")
	}

	// Duplicate callbacks must leave the recovery owner and a foreign live ref alone.
	g1.Retain()
	settleCalls := prov.settleCalls.Load()
	_ = ex.settleRequestAuthority(ctx, nil)
	_ = ex.releaseRequestAuthority(ctx)
	if got := g1.LiveRefs(); got != 1 {
		t.Fatalf("duplicate terminal callbacks released a foreign live reference; live refs=%d want 1", got)
	}
	if prov.settleCalls.Load() != settleCalls {
		t.Fatal("duplicate callback retried settlement after recovery took ownership")
	}
	g1.Release()

	// Terminal recovery converges the durable row and clears pending ownership.
	prov.settleErr = nil
	prov.invokeOK.Store(true)
	effect, err := terminalworkapp.NewAuthorityRequestEffectProvider(terminalworkapp.AuthorityRequestEffectConfig{
		ProviderID: "quota", Provider: prov, Version: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := terminalworkapp.NewRegistry()
	if err := reg.Register(effect); err != nil {
		t.Fatal(err)
	}
	proc, err := terminalworkapp.NewProcessor(store, reg, terminalworkapp.Config{
		OwnerID: "recovery", ClaimTTL: time.Minute, ClaimLimit: 10,
		Clock: phase45Clock{t: clock},
		OnTerminalDone: func(rec terminalwork.WorkRecord) {
			defer func() { _ = recover() }()
			gid, perr := strconv.ParseInt(strings.TrimSpace(rec.Versions.ExecutableGenerationID()), 10, 64)
			if perr != nil || gid <= 0 {
				return
			}
			pub.ClearPendingWork(gid, rec.WorkID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.ProcessDue(context.Background()); err != nil {
		t.Fatalf("process recovery: %v", err)
	}
	if g1.HasPendingOwnership() {
		t.Fatal("completed recovery must clear pending ownership")
	}
	if !pub.CanRemoveProvider("quota") {
		t.Fatal("drained recovery must stop blocking provider removal")
	}

	if _, err := pub.PublishExecutable(compileRecoverableGeneration(t, "handoff-g3", prov)); err != nil {
		t.Fatalf("publish g3: %v", err)
	}
	if got := pub.LookupExecutable(g1.ID); got != nil {
		t.Fatalf("recovered generation %d still resolves after publication: %+v", g1.ID, got)
	}
	if pub.CurrentExecutable().Version != "handoff-g3" {
		t.Fatalf("active generation = %q, want handoff-g3", pub.CurrentExecutable().Version)
	}
}

// TestRequestAuthority_PartialDurableHandoffKeepsLiveGeneration proves an
// incomplete handoff keeps the live reference: only a fully accepted transfer
// of the remaining work may release it. One provider accepts its durable row,
// the other is rejected, so the request still owns work that nothing else holds.
func TestRequestAuthority_PartialDurableHandoffKeepsLiveGeneration(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)
	inner, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "gen-handoff-partial",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &selectiveFailIntentStore{
		MemoryStore:  inner,
		failProvider: "quota-1",
		err:          errors.New("durable append rejected"),
	}
	pub := snapshotgen.NewPublisher()
	intents := terminalworkapp.NewIntentService(store, terminalworkapp.IntentServiceConfig{
		Clock:             func() time.Time { return clock },
		Pins:              terminalworkapp.NewGenerationPinTracker(),
		ExecutablePending: publisherPendingBinder{pub: pub},
	})
	provA := &countingSettleProvider{id: "quota-0", settleErr: errors.New("authority outage")}
	provB := &countingSettleProvider{id: "quota-1", settleErr: errors.New("authority outage")}
	g1 := compileRecoverableGeneration(t, "partial-g1", provA, provB)
	if _, err := pub.PublishExecutable(g1); err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	ex := &Executor{AccountingRuntime: AccountingRuntime{
		RequestCoordinator: &authoritycoord.RequestCoordinator{
			Slots: []authoritycoord.RequestSlot{
				{ID: "quota-0", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provA, Strength: authority.StrengthRequired},
				{ID: "quota-1", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: provB, Strength: authority.StrengthRequired},
			},
		},
		TerminalWork:       intents,
		SnapshotGeneration: pub,
	}}
	ctx, err := ex.admitRequestAuthorityOnce(context.Background(), "req-partial-handoff", "a-1", "trace-partial", scope.PrincipalScopeView{})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	err = ex.settleRequestAuthority(ctx, nil)
	if !errors.Is(err, terminalworkapp.ErrDurablePending) {
		t.Fatalf("settle got %v want ErrDurablePending", err)
	}
	if !errors.Is(err, terminalworkapp.ErrDurableIntentRejected) {
		t.Fatalf("settle must report the rejected half of a partial handoff, got %v", err)
	}
	if got := g1.LiveRefs(); got != 1 {
		t.Fatalf("partial handoff must keep the live reference; live refs=%d want 1", got)
	}
	if !g1.HasPendingOwnership() {
		t.Fatal("the accepted provider must still own durable work on the generation")
	}
	if pub.CanRemoveProvider("quota-1") {
		t.Fatal("a request still holding an unrecorded provider must block its removal")
	}

	// Once the rejected provider is accepted too, the live reference is released.
	store.err = nil
	if err := ex.settleRequestAuthority(ctx, nil); !errors.Is(err, terminalworkapp.ErrDurablePending) {
		t.Fatalf("retry settle = %v want ErrDurablePending", err)
	}
	if got := g1.LiveRefs(); got != 0 {
		t.Fatalf("complete handoff must release the live reference; live refs=%d want 0", got)
	}
	if !g1.HasPendingOwnership() {
		t.Fatal("recovery entries must keep owning the generation until they drain")
	}
}

// TestRequestAuthority_SuccessReleasesBoundGenerationExactlyOnce covers the two
// direct terminal paths: successful settlement and successful release both drop
// the live reference, and a duplicate callback cannot drop a foreign one.
func TestRequestAuthority_SuccessReleasesBoundGenerationExactlyOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		finish  func(*Executor, context.Context) error
		settled bool
	}{
		{
			name:    "settle",
			finish:  func(ex *Executor, ctx context.Context) error { return ex.settleRequestAuthority(ctx, nil) },
			settled: true,
		},
		{
			name:   "release",
			finish: func(ex *Executor, ctx context.Context) error { return ex.releaseRequestAuthority(ctx) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pub := snapshotgen.NewPublisher()
			prov := &countingSettleProvider{id: "quota"}
			g1 := compileRecoverableGeneration(t, "success-g1", prov)
			if _, err := pub.PublishExecutable(g1); err != nil {
				t.Fatalf("publish g1: %v", err)
			}
			ex := &Executor{AccountingRuntime: AccountingRuntime{
				RequestCoordinator: &authoritycoord.RequestCoordinator{
					Slots: []authoritycoord.RequestSlot{{
						ID: "quota", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: prov, Strength: authority.StrengthRequired,
					}},
				},
				SnapshotGeneration: pub,
			}}
			ctx, err := ex.admitRequestAuthorityOnce(context.Background(), "req-success", "a-1", "trace-success", scope.PrincipalScopeView{})
			if err != nil {
				t.Fatalf("admit: %v", err)
			}
			if got := g1.LiveRefs(); got != 1 {
				t.Fatalf("live refs after admit = %d, want 1", got)
			}
			if err := tc.finish(ex, ctx); err != nil {
				t.Fatalf("finish: %v", err)
			}
			if got := g1.LiveRefs(); got != 0 {
				t.Fatalf("successful terminal path must release the live reference; live refs=%d want 0", got)
			}
			if !tc.settled {
				return
			}
			// A second terminal callback must be a no-op on the released reference.
			if err := ex.releaseRequestAuthority(ctx); err != nil {
				t.Fatalf("repeat release: %v", err)
			}
			if got := g1.LiveRefs(); got != 0 {
				t.Fatalf("duplicate terminal callback changed live refs to %d, want 0", got)
			}
		})
	}
}
