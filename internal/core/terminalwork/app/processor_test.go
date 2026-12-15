package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// Phase 4.4 RED/GREEN processor contracts (requirements 8.4–8.8, design D4, D5, D9).

type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type fakeProvider struct {
	id    string
	kinds []sdk.WorkKind
	ver   string

	mu        sync.Mutex
	calls     []string
	inflight  atomic.Int32
	maxIn     atomic.Int32
	fn        func(ctx context.Context, rec terminalwork.WorkRecord, key string) error
	blockCh   chan struct{}
	enteredCh chan struct{}
}

func (p *fakeProvider) ProviderID() string             { return p.id }
func (p *fakeProvider) SupportedKinds() []sdk.WorkKind { return p.kinds }
func (p *fakeProvider) Version() string                { return p.ver }

func (p *fakeProvider) Invoke(ctx context.Context, rec terminalwork.WorkRecord, key string) error {
	n := p.inflight.Add(1)
	defer p.inflight.Add(-1)
	for {
		cur := p.maxIn.Load()
		if n <= cur || p.maxIn.CompareAndSwap(cur, n) {
			break
		}
	}
	p.mu.Lock()
	p.calls = append(p.calls, key)
	p.mu.Unlock()
	if p.enteredCh != nil {
		select {
		case p.enteredCh <- struct{}{}:
		default:
		}
	}
	if p.blockCh != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.blockCh:
		}
	}
	if p.fn != nil {
		return p.fn(ctx, rec, key)
	}
	return nil
}

func (p *fakeProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *fakeProvider) callKeys() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := append([]string(nil), p.calls...)
	return out
}

func sampleRec(workID, sourceKey, provider string, kind sdk.WorkKind) terminalwork.WorkRecord {
	return terminalwork.WorkRecord{
		WorkID:         workID,
		SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: sourceKey},
		PayloadVersion: 1,
		Kind:           kind,
		State:          sdk.WorkStateIntent,
		ProviderID:     provider,
		Lifecycle:      terminalwork.LifecycleCorrelation{RequestID: "req-1", AttemptID: "att-1", TraceID: "tr-1"},
		Versions:       terminalwork.BoundVersions{GenerationID: "g1", ProviderID: provider, RatingID: "r1"},
		Payload:        []byte(`{"ok":true}`),
	}
}

func openStore(t *testing.T, clock *manualClock) *workstore.MemoryStore {
	t.Helper()
	s, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "proc-test",
		Now:     clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func seedPending(t *testing.T, store *workstore.MemoryStore, clock *manualClock, rec terminalwork.WorkRecord) {
	t.Helper()
	ctx := context.Background()
	if err := store.AppendIntent(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := store.PromotePending(ctx, terminalwork.PromotePendingCommand{WorkID: rec.WorkID, Now: clock.Now()}); err != nil {
		t.Fatal(err)
	}
}

func newProc(t *testing.T, store app.WorkStore, reg *app.Registry, clock *manualClock, cfg app.Config) *app.Processor {
	t.Helper()
	cfg.OwnerID = "worker-1"
	cfg.ClaimTTL = time.Minute
	cfg.Clock = clock
	if cfg.ClaimLimit == 0 {
		cfg.ClaimLimit = 8
	}
	if cfg.GlobalMax == 0 {
		cfg.GlobalMax = 8
	}
	if cfg.PerProviderMax == 0 {
		cfg.PerProviderMax = 8
	}
	cfg.RetrySchedule = terminalwork.RetrySchedule{Initial: time.Second, Multiplier: 2, Max: 8 * time.Second}
	p, err := app.NewProcessor(store, reg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRegistry_RejectsDuplicateNilAndCapability(t *testing.T) {
	t.Parallel()
	reg := app.NewRegistry()
	p := &fakeProvider{id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"}
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(p); !errors.Is(err, app.ErrDuplicateProvider) {
		t.Fatalf("duplicate got %v", err)
	}
	if err := reg.Register(nil); !errors.Is(err, app.ErrNilProvider) {
		t.Fatalf("nil got %v", err)
	}
	var typedNil *fakeProvider
	if err := reg.Register(typedNil); !errors.Is(err, app.ErrNilProvider) {
		t.Fatalf("typed nil got %v", err)
	}
	bad := &fakeProvider{id: "prov-b", kinds: []sdk.WorkKind{sdk.WorkKind("nope")}, ver: "1"}
	if err := reg.Register(bad); !errors.Is(err, app.ErrUnsupportedKind) {
		t.Fatalf("bad kind got %v", err)
	}
	if _, err := reg.Resolve("missing", sdk.WorkKindSettleRequestProvider); !errors.Is(err, app.ErrMissingProvider) {
		t.Fatalf("missing got %v", err)
	}
	if _, err := reg.Resolve("prov-a", sdk.WorkKindCompensateProvider); !errors.Is(err, app.ErrUnsupportedKind) {
		t.Fatalf("capability got %v", err)
	}
	got, err := reg.Resolve("prov-a", sdk.WorkKindSettleRequestProvider)
	if err != nil || got.ProviderID() != "prov-a" {
		t.Fatalf("resolve got=%v err=%v", got, err)
	}
	noVer := &fakeProvider{id: "prov-c", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: ""}
	if err := reg.Register(noVer); !errors.Is(err, app.ErrMalformedProvider) {
		t.Fatalf("empty version got %v", err)
	}
}

func TestProcessor_TimeoutRetries(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrProviderTimeout },
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-to", "sk-to", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	if err := p.ProcessDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetByWorkID(context.Background(), "w-to")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != sdk.WorkStateRetry || got.Error.Code != "timeout" || got.Error.Permanent {
		t.Fatalf("got %+v", got)
	}
	if prov.callCount() != 1 {
		t.Fatalf("calls=%d", prov.callCount())
	}
}

func TestProcessor_PanicRecoversToRetry(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { panic("boom") },
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-panic", "sk-panic", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	mustProcessorPanic(t, p.ProcessDue(t.Context()))
	got, _ := store.GetByWorkID(context.Background(), "w-panic")
	if got.State != sdk.WorkStateRetry || got.Error.Code != "ambiguous_commit" {
		t.Fatalf("got %+v", got)
	}
}

func TestProcessor_OutageRetries(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrProviderOutage },
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-out", "sk-out", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	_ = p.ProcessDue(context.Background())
	got, _ := store.GetByWorkID(context.Background(), "w-out")
	if got.State != sdk.WorkStateRetry || got.Error.Code != "outage" {
		t.Fatalf("got %+v", got)
	}
}

func TestProcessor_AmbiguousCommitIdempotent(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	var attempts atomic.Int32
	seen := map[string]int{}
	var mu sync.Mutex
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(_ context.Context, _ terminalwork.WorkRecord, key string) error {
			mu.Lock()
			seen[key]++
			n := seen[key]
			mu.Unlock()
			attempts.Add(1)
			if n == 1 {
				return app.ErrAmbiguousCommit
			}
			return nil // idempotent replay
		},
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-amb", "sk-amb", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	_ = p.ProcessDue(context.Background())
	got, _ := store.GetByWorkID(context.Background(), "w-amb")
	if got.State != sdk.WorkStateRetry {
		t.Fatalf("first pass state=%s", got.State)
	}
	clock.set(got.NextRetryAt)
	_ = p.ProcessDue(context.Background())
	got, _ = store.GetByWorkID(context.Background(), "w-amb")
	if got.State != sdk.WorkStateCompleted {
		t.Fatalf("second pass state=%s", got.State)
	}
	keys := prov.callKeys()
	if len(keys) != 2 || keys[0] != keys[1] || keys[0] != "v1:sk-amb" {
		t.Fatalf("keys=%v", keys)
	}
}

func TestProcessor_PartialProvidersNotRepeated(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	ok := &fakeProvider{id: "prov-ok", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"}
	bad := &fakeProvider{
		id: "prov-bad", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrProviderOutage },
	}
	reg := app.NewRegistry()
	_ = reg.Register(ok)
	_ = reg.Register(bad)
	seedPending(t, store, clock, sampleRec("w-ok", "sk-ok", "prov-ok", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w-bad", "sk-bad", "prov-bad", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{ClaimLimit: 2})
	_ = p.ProcessDue(context.Background())
	if ok.callCount() != 1 {
		t.Fatalf("ok calls=%d", ok.callCount())
	}
	badRec, _ := store.GetByWorkID(context.Background(), "w-bad")
	clock.set(badRec.NextRetryAt)
	_ = p.ProcessDue(context.Background())
	if ok.callCount() != 1 {
		t.Fatalf("completed provider repeated: calls=%d", ok.callCount())
	}
	if bad.callCount() != 2 {
		t.Fatalf("bad calls=%d", bad.callCount())
	}
}

func TestProcessor_RestartDoesNotRepeatCompleted(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	state := workstore.NewMemoryState()
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "restart", State: state, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	prov := &fakeProvider{id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-done", "sk-done", "prov-a", sdk.WorkKindSettleRequestProvider))
	p1 := newProc(t, store, reg, clock, app.Config{})
	_ = p1.ProcessDue(context.Background())
	if prov.callCount() != 1 {
		t.Fatalf("calls=%d", prov.callCount())
	}
	// Simulate process restart with shared durable state.
	store2, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "restart", State: state, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	p2 := newProc(t, store2, reg, clock, app.Config{})
	_ = p2.ProcessDue(context.Background())
	if prov.callCount() != 1 {
		t.Fatalf("restart repeated completed work: calls=%d", prov.callCount())
	}
	got, _ := store2.GetByWorkID(context.Background(), "w-done")
	if got.State != sdk.WorkStateCompleted {
		t.Fatalf("state=%s", got.State)
	}
}

func TestProcessor_MissingProviderRetriesThenCompletes(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	reg := app.NewRegistry()
	seedPending(t, store, clock, sampleRec("w-miss", "sk-miss", "ghost", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	_ = p.ProcessDue(context.Background())
	got, _ := store.GetByWorkID(context.Background(), "w-miss")
	if got.State != sdk.WorkStateRetry || got.Error.Code != "missing_provider" || got.Error.Permanent {
		t.Fatalf("missing provider must retry, got %+v", got)
	}
	ids := p.UnresolvedProviderIDs()
	if len(ids) != 1 || ids[0] != "ghost" {
		t.Fatalf("unresolved=%v", ids)
	}
	prov := &fakeProvider{id: "ghost", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"}
	if err := reg.Register(prov); err != nil {
		t.Fatal(err)
	}
	clock.set(got.NextRetryAt)
	_ = p.ProcessDue(context.Background())
	got, _ = store.GetByWorkID(context.Background(), "w-miss")
	if got.State != sdk.WorkStateCompleted {
		t.Fatalf("after register state=%s", got.State)
	}
	if len(p.UnresolvedProviderIDs()) != 0 {
		t.Fatalf("unresolved after resolve=%v", p.UnresolvedProviderIDs())
	}
}

func TestProcessor_InvalidPayloadQuarantines(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrInvalidPayload },
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-badp", "sk-badp", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	_ = p.ProcessDue(context.Background())
	got, _ := store.GetByWorkID(context.Background(), "w-badp")
	if got.State != sdk.WorkStateQuarantined || got.Error.Code != "invalid_payload" {
		t.Fatalf("got %+v", got)
	}
}

func TestProcessor_ShutdownCancelsInFlight(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	entered := make(chan struct{}, 1)
	block := make(chan struct{})
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		enteredCh: entered,
		blockCh:   block,
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-shut", "sk-shut", "prov-a", sdk.WorkKindSettleRequestProvider))
	tick := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{TickC: tick, ClaimLimit: 1})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	tick <- struct{}{}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("invoke did not start")
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.Shutdown(shutCtx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	close(block) // unblock if still waiting
	got, _ := store.GetByWorkID(context.Background(), "w-shut")
	if got.State != sdk.WorkStateRetry {
		t.Fatalf("state after shutdown=%s want retry", got.State)
	}
}

func TestProcessor_RenewPulseExtendsClaim(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	entered := make(chan struct{}, 1)
	block := make(chan struct{})
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		enteredCh: entered,
		blockCh:   block,
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-renew", "sk-renew", "prov-a", sdk.WorkKindSettleRequestProvider))
	pulse := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{RenewPulse: pulse, ClaimTTL: time.Minute, ClaimLimit: 1})

	done := make(chan error, 1)
	go func() { done <- p.ProcessDue(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("invoke did not start")
	}
	before, _ := store.GetByWorkID(context.Background(), "w-renew")
	clock.set(clock.Now().Add(30 * time.Second))
	pulse <- struct{}{}
	// Allow renew goroutine to apply.
	deadline := time.Now().Add(2 * time.Second)
	for {
		after, _ := store.GetByWorkID(context.Background(), "w-renew")
		if after.Lease.ExpiresAt.After(before.Lease.ExpiresAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lease not renewed: before=%v after=%v", before.Lease.ExpiresAt, after.Lease.ExpiresAt)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetByWorkID(context.Background(), "w-renew")
	if got.State != sdk.WorkStateCompleted {
		t.Fatalf("state=%s", got.State)
	}
}

func TestProcessor_GlobalAndPerProviderMax(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)

	var globalInflight atomic.Int32
	var globalMax atomic.Int32
	gate := make(chan struct{})
	makeProv := func(id string) *fakeProvider {
		return &fakeProvider{
			id: id, kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
			fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
				n := globalInflight.Add(1)
				defer globalInflight.Add(-1)
				for {
					cur := globalMax.Load()
					if n <= cur || globalMax.CompareAndSwap(cur, n) {
						break
					}
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-gate:
					return nil
				}
			},
		}
	}
	provA := makeProv("prov-a")
	provB := makeProv("prov-b")
	reg := app.NewRegistry()
	_ = reg.Register(provA)
	_ = reg.Register(provB)
	seedPending(t, store, clock, sampleRec("w1", "sk1", "prov-a", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w2", "sk2", "prov-a", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w3", "sk3", "prov-b", sdk.WorkKindSettleRequestProvider))

	p := newProc(t, store, reg, clock, app.Config{ClaimLimit: 3, GlobalMax: 1, PerProviderMax: 1})
	done := make(chan error, 1)
	go func() { done <- p.ProcessDue(context.Background()) }()

	deadline := time.Now().Add(2 * time.Second)
	for globalMax.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if globalMax.Load() != 1 {
		t.Fatalf("global max observed=%d want 1", globalMax.Load())
	}
	if provA.maxIn.Load() > 1 {
		t.Fatalf("per-provider max breached: %d", provA.maxIn.Load())
	}
	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ProcessDue hung")
	}
}

type claimGateStore struct {
	app.WorkStore
	enter   chan struct{}
	release chan struct{}
	active  atomic.Int32
	max     atomic.Int32
}

func (s *claimGateStore) ClaimDue(ctx context.Context, cmd terminalwork.ClaimDueCommand) ([]terminalwork.WorkRecord, error) {
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for {
		cur := s.max.Load()
		if n <= cur || s.max.CompareAndSwap(cur, n) {
			break
		}
	}
	if s.enter != nil {
		select {
		case s.enter <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.release:
		}
	}
	return s.WorkStore.ClaimDue(ctx, cmd)
}

func TestProcessor_ProcessDueSerializesOverlap(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base := openStore(t, clock)
	enter := make(chan struct{}, 2)
	release := make(chan struct{})
	store := &claimGateStore{WorkStore: base, enter: enter, release: release}
	prov := &fakeProvider{id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, base, clock, sampleRec("w-a", "sk-a", "prov-a", sdk.WorkKindSettleRequestProvider))
	seedPending(t, base, clock, sampleRec("w-b", "sk-b", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{ClaimLimit: 1})

	errCh := make(chan error, 2)
	go func() { errCh <- p.ProcessDue(context.Background()) }()
	go func() { errCh <- p.ProcessDue(context.Background()) }()
	select {
	case <-enter:
	case <-time.After(2 * time.Second):
		t.Fatal("ClaimDue did not start")
	}
	if store.max.Load() != 1 {
		t.Fatalf("overlapping ClaimDue max=%d", store.max.Load())
	}
	close(release)
	for range 2 {
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ProcessDue hung")
		}
	}
}

type renewFailStore struct {
	app.WorkStore
	failRenew atomic.Bool
	renewed   atomic.Int32
}

func (s *renewFailStore) RenewClaim(ctx context.Context, cmd terminalwork.RenewClaimCommand) error {
	s.renewed.Add(1)
	if s.failRenew.Load() {
		return errors.New("lease lost")
	}
	return s.WorkStore.RenewClaim(ctx, cmd)
}

func TestProcessor_RenewFailureCancelsAndRecoversAfterTTL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base := openStore(t, clock)
	store := &renewFailStore{WorkStore: base}
	store.failRenew.Store(true)
	entered := make(chan struct{}, 1)
	var calls atomic.Int32
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		enteredCh: entered,
		fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
			if calls.Add(1) > 1 {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		},
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, base, clock, sampleRec("w-rf", "sk-rf", "prov-a", sdk.WorkKindSettleRequestProvider))
	pulse := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{RenewPulse: pulse, ClaimLimit: 1})
	done := make(chan error, 1)
	go func() { done <- p.ProcessDue(ctx) }()
	awaitProcessorSignal(ctx, t, entered)
	sendProcessorPulse(ctx, t, pulse)
	select {
	case err := <-done:
		if !errors.Is(err, app.ErrClaimRenewFailed) {
			t.Fatalf("expected classified renewal failure, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("ProcessDue hung after renew fail")
	}
	assertProcessorRow(t, base, "w-rf", sdk.WorkStateClaimed, "")
	if err := p.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || store.renewed.Load() < 1 {
		t.Fatalf("calls=%d renewed=%d", calls.Load(), store.renewed.Load())
	}
	clock.set(clock.Now().Add(time.Minute))
	if err := p.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	assertProcessorRow(t, base, "w-rf", sdk.WorkStateCompleted, "")
	keys := prov.callKeys()
	if len(keys) != 2 || keys[0] != "v1:sk-rf" || keys[0] != keys[1] {
		t.Fatalf("TTL recovery changed idempotency key: %v", keys)
	}
}

func TestProcessor_ShutdownTimeoutThenRestart(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	entered := make(chan struct{}, 1)
	block := make(chan struct{})
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		enteredCh: entered,
		blockCh:   block,
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-to", "sk-to", "prov-a", sdk.WorkKindSettleRequestProvider))
	tick := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{TickC: tick, ClaimLimit: 1})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	tick <- struct{}{}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("invoke did not start")
	}
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Shutdown(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("timeout shutdown got %v", err)
	}
	if !p.Running() {
		t.Fatal("expected still running until invoke exits")
	}
	close(block)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if err := p.Shutdown(waitCtx); err != nil {
		t.Fatalf("drain shutdown: %v", err)
	}
	if p.Running() {
		t.Fatal("expected stopped")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("idempotent shutdown: %v", err)
	}
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !p.Running() {
		t.Fatal("expected running after restart")
	}
	_ = p.Shutdown(context.Background())
}

func TestProcessor_OwnedTickIntervalContinuous(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	processed := make(chan struct{}, 1)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error {
			select {
			case processed <- struct{}{}:
			default:
			}
			return nil
		},
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-tick", "sk-tick", "prov-a", sdk.WorkKindSettleRequestProvider))
	pulse := make(chan time.Time, 2)
	stopped := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{
		TickInterval: time.Second,
		NewTicker: func(time.Duration) app.Ticker {
			return &manualTicker{ch: pulse, stopped: stopped}
		},
	})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !p.Readiness().Running {
		t.Fatal("readiness running")
	}
	pulse <- clock.Now()
	select {
	case <-processed:
	case <-time.After(2 * time.Second):
		t.Fatal("tick did not process work")
	}
	deadline := time.Now().Add(2 * time.Second)
	var got terminalwork.WorkRecord
	for {
		var err error
		got, err = store.GetByWorkID(context.Background(), "w-tick")
		if err == nil && got.State == sdk.WorkStateCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state=%s err=%v", got.State, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("ticker not stopped")
	}
}

type manualTicker struct {
	ch      chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func (m *manualTicker) C() <-chan time.Time { return m.ch }
func (m *manualTicker) Stop() {
	m.once.Do(func() { close(m.stopped) })
}

func TestProcessor_LifecycleNoGoroutineLeak(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-life", "sk-life", "prov-a", sdk.WorkKindSettleRequestProvider))

	tick := make(chan struct{})
	p := newProc(t, store, reg, clock, app.Config{TickC: tick, ClaimLimit: 1})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !p.Running() {
		t.Fatal("expected running after Start")
	}
	tick <- struct{}{}

	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := store.GetByWorkID(context.Background(), "w-life")
		if err == nil && got.State == sdk.WorkStateCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("work not completed: err=%v state=%v", err, got.State)
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if p.Running() {
		t.Fatal("expected stopped after Shutdown")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("idempotent shutdown: %v", err)
	}
}

type recordingAuthority struct {
	id           string
	settleCalls  atomic.Int32
	releaseCalls atomic.Int32
	lastHandles  atomic.Value
	settleErr    error
	releaseErr   error
}

func (p *recordingAuthority) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	return authority.Decision{Kind: authority.DecisionAllow}, nil
}

func (p *recordingAuthority) SettleRequest(_ context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	p.settleCalls.Add(1)
	p.lastHandles.Store(append([]string(nil), in.Handles...))
	if p.settleErr != nil {
		return authority.Settlement{}, p.settleErr
	}
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (p *recordingAuthority) ReleaseRequest(_ context.Context, in authority.RequestRelease) error {
	p.releaseCalls.Add(1)
	p.lastHandles.Store(append([]string(nil), in.Handles...))
	return p.releaseErr
}

func TestAuthorityEffectProviderDecodesPayloadAndSettles(t *testing.T) {
	t.Parallel()
	inner := &recordingAuthority{id: "quota"}
	effect, err := app.NewAuthorityRequestEffectProvider(app.AuthorityRequestEffectConfig{
		ProviderID: "quota",
		Provider:   inner,
		Version:    "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"handles": []string{"h-a", "h-b"}})
	rec := terminalwork.WorkRecord{
		WorkID:     "tw_eff",
		SourceKey:  terminalwork.SourceKey{IdentityVersion: 1, Key: "sk_eff"},
		Kind:       sdk.WorkKindSettleRequestProvider,
		State:      sdk.WorkStateClaimed,
		ProviderID: "quota",
		Lifecycle:  terminalwork.LifecycleCorrelation{RequestID: "req-eff", AttemptID: "a-1"},
		Payload:    payload,
	}
	if err := effect.Invoke(context.Background(), rec, rec.SourceKey.String()); err != nil {
		t.Fatal(err)
	}
	if inner.settleCalls.Load() != 1 {
		t.Fatalf("SettleRequest calls=%d want 1", inner.settleCalls.Load())
	}
	got, _ := inner.lastHandles.Load().([]string)
	if len(got) != 2 || got[0] != "h-a" || got[1] != "h-b" {
		t.Fatalf("handles=%v want [h-a h-b]", got)
	}
}

func TestAuthorityEffectProviderReleaseAndRestartCompletes(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 7, 20, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "effect-restart",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	inner := &recordingAuthority{id: "quota", settleErr: errors.New("down")}
	effect, err := app.NewAuthorityRequestEffectProvider(app.AuthorityRequestEffectConfig{
		ProviderID: "quota",
		Provider:   inner,
		Version:    "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	intents := app.NewIntentService(store, app.IntentServiceConfig{Clock: func() time.Time { return clock }})
	if err := intents.AcceptSettleFailure(context.Background(), app.SettleFailureInput{
		RequestID:  "req-eff-rst",
		AttemptID:  "a-1",
		ProviderID: "quota",
		Handles:    []string{"h1"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}); err != nil {
		t.Fatal(err)
	}
	inner.settleErr = nil
	reg := app.NewRegistry()
	if err := reg.Register(effect); err != nil {
		t.Fatal(err)
	}
	proc, err := app.NewProcessor(store, reg, app.Config{
		OwnerID:    "effect-worker",
		ClaimTTL:   time.Minute,
		ClaimLimit: 10,
		Clock:      fixedNow{t: clock},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.ProcessDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if inner.settleCalls.Load() < 1 {
		t.Fatal("processor must invoke authority SettleRequest via effect adapter")
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-eff-rst",
		State:     sdk.WorkStateCompleted,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) == 0 {
		t.Fatal("work must complete after authority effect success")
	}
}

func TestAuthorityEffectProviderReleaseDecodesHandle(t *testing.T) {
	t.Parallel()
	inner := &recordingAuthority{id: "quota"}
	effect, err := app.NewAuthorityRequestEffectProvider(app.AuthorityRequestEffectConfig{
		ProviderID: "quota",
		Provider:   inner,
		Version:    "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"handles": []string{"lease-h1"}})
	rec := terminalwork.WorkRecord{
		WorkID:     "tw_rel",
		SourceKey:  terminalwork.SourceKey{IdentityVersion: 1, Key: "sk_rel"},
		Kind:       sdk.WorkKindReleaseRequestProvider,
		State:      sdk.WorkStateClaimed,
		ProviderID: "quota",
		Lifecycle:  terminalwork.LifecycleCorrelation{RequestID: "req-rel"},
		Payload:    payload,
	}
	if err := effect.Invoke(context.Background(), rec, rec.SourceKey.String()); err != nil {
		t.Fatal(err)
	}
	if inner.releaseCalls.Load() != 1 {
		t.Fatalf("ReleaseRequest calls=%d want 1", inner.releaseCalls.Load())
	}
}

type fixedNow struct{ t time.Time }

func (c fixedNow) Now() time.Time { return c.t }

func TestProcessorBoundedErrorMessageNeverPersistsRawInvokeError(t *testing.T) {
	t.Parallel()
	const secret = "INVOKE_SECRET_TOKEN=supersecret"
	clock := &manualClock{t: time.Date(2026, 7, 18, 10, 12, 0, 0, time.UTC)}
	store := openStore(t, clock)
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error {
			return errors.New("provider boom: " + secret)
		},
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-priv", "sk-priv", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{})
	_ = p.ProcessDue(context.Background())
	got, err := store.GetByWorkID(context.Background(), "w-priv")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != sdk.WorkStateRetry {
		t.Fatalf("state=%q want retry", got.State)
	}
	if got.Error.Code == "" {
		t.Fatal("expected classified error code")
	}
	if strings.Contains(got.Error.Message, secret) || strings.Contains(got.Error.Message, "provider boom") {
		t.Fatalf("BoundedError.Message leaked raw invoke error: %q", got.Error.Message)
	}
	if got.Error.Message == "" {
		t.Fatal("expected fixed safe message")
	}
}

func TestReorderedHandlesAreIdempotentReplay(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 7, 10, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "intent-reorder",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewIntentService(store, app.IntentServiceConfig{Clock: func() time.Time { return clock }})
	in := app.SettleFailureInput{
		RequestID:  "req-reorder",
		AttemptID:  "att-1",
		TraceID:    "tr-1",
		ProviderID: "quota",
		Handles:    []string{"h-b", "h-a"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}
	if err := svc.AcceptSettleFailure(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	// Same handles, different order — must SameIntentReplay, not collision.
	in.Handles = []string{"h-a", "h-b"}
	if err := svc.AcceptSettleFailure(context.Background(), in); err != nil {
		t.Fatalf("reordered handles must be idempotent replay: %v", err)
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-reorder",
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("rows=%d want 1", len(page.Records))
	}
	var payload struct {
		Handles []string `json:"handles"`
	}
	if err := json.Unmarshal(page.Records[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Handles) != 2 || payload.Handles[0] != "h-a" || payload.Handles[1] != "h-b" {
		t.Fatalf("payload handles=%v want sorted [h-a h-b]", payload.Handles)
	}
}

func TestDistinctAttemptsDoNotCollide(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 7, 15, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "intent-attempt",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewIntentService(store, app.IntentServiceConfig{Clock: func() time.Time { return clock }})
	base := app.SettleFailureInput{
		RequestID:  "req-att",
		ProviderID: "quota",
		Handles:    []string{"h1"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "quota"},
	}
	a := base
	a.AttemptID = "att-1"
	a.TraceID = "tr-1"
	b := base
	b.AttemptID = "att-2"
	b.TraceID = "tr-1"
	if err := svc.AcceptSettleFailure(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := svc.AcceptSettleFailure(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: "req-att",
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 {
		t.Fatalf("rows=%d want 2 distinct attempt identities", len(page.Records))
	}
	if page.Records[0].WorkID == page.Records[1].WorkID {
		t.Fatal("distinct attempts must not share WorkID")
	}
}

func TestIntentIdentityUsesHashNotConcatenation(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 6, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "intent-hash",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewIntentService(store, app.IntentServiceConfig{Clock: func() time.Time { return clock }})
	secret := "SECRET_HANDLE_VALUE"
	hostileReq := "req:with|delims"
	hostileProv := "prov:a|b"
	hostileHandle := "h1:" + secret + "|extra"
	if err := svc.AcceptSettleFailure(context.Background(), app.SettleFailureInput{
		RequestID:  hostileReq,
		ProviderID: hostileProv,
		Handles:    []string{hostileHandle, "h2"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: hostileProv},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: hostileReq,
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("rows=%d want 1", len(page.Records))
	}
	rec := page.Records[0]
	idBlob := rec.WorkID + rec.SourceKey.Key + rec.SourceKey.String()
	for _, leak := range []string{hostileReq, hostileProv, hostileHandle, secret, "settle:"} {
		if strings.Contains(idBlob, leak) {
			t.Fatalf("identity leaked %q into work_id/source_key: work_id=%q source=%q", leak, rec.WorkID, rec.SourceKey.String())
		}
	}
	if !strings.HasPrefix(rec.WorkID, "tw_") {
		t.Fatalf("work_id=%q want tw_ hash prefix", rec.WorkID)
	}
	if rec.SourceKey.IdentityVersion != 1 || !strings.HasPrefix(rec.SourceKey.Key, "sk_") {
		t.Fatalf("source_key=%+v want v1 sk_ hash", rec.SourceKey)
	}
	// Replay must be idempotent under the same logical identity.
	if err := svc.AcceptSettleFailure(context.Background(), app.SettleFailureInput{
		RequestID:  hostileReq,
		ProviderID: hostileProv,
		Handles:    []string{hostileHandle, "h2"},
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: hostileProv},
	}); err != nil {
		t.Fatal(err)
	}
	page2, err := store.List(context.Background(), workstore.Query{
		RequestID: hostileReq,
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Records) != 1 {
		t.Fatalf("idempotent replay rows=%d want 1", len(page2.Records))
	}
	if page2.Records[0].WorkID != rec.WorkID {
		t.Fatalf("work_id changed on replay: %q vs %q", page2.Records[0].WorkID, rec.WorkID)
	}
}

func TestReleaseIntentIdentityHashedAndIdempotent(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 6, 5, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "intent-release-hash",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewIntentService(store, app.IntentServiceConfig{Clock: func() time.Time { return clock }})
	reqID := "req|rel:1"
	provID := "quota:prov"
	handle := "lease:h|secret"
	in := app.ReleaseFailureInput{
		RequestID:  reqID,
		ProviderID: provID,
		Handle:     handle,
		Versions:   terminalwork.BoundVersions{GenerationID: "g1", ProviderID: provID},
	}
	if err := svc.AcceptReleaseFailure(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := svc.AcceptReleaseFailure(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	page, err := store.List(context.Background(), workstore.Query{
		RequestID: reqID,
		States:    []sdk.WorkState{sdk.WorkStatePending, sdk.WorkStateIntent},
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("rows=%d want 1", len(page.Records))
	}
	blob := page.Records[0].WorkID + page.Records[0].SourceKey.Key
	for _, leak := range []string{reqID, provID, handle, "release:"} {
		if strings.Contains(blob, leak) {
			t.Fatalf("release identity leaked %q: %q", leak, blob)
		}
	}
}

func TestMetricsSnapshotFailsLoudOnQueryError(t *testing.T) {
	t.Parallel()
	obs := app.NewMetricsObserver(failingQueryStore{}, app.MetricsConfig{})
	snap, err := obs.Snapshot(context.Background())
	if err == nil {
		t.Fatal("expected snapshot error on store failure")
	}
	if snap.Backlog != 0 || snap.Pending != 0 {
		t.Fatalf("failed snapshot must not invent ready-zero counts: %+v", snap)
	}
	if !errors.Is(err, errQueryBoom) {
		t.Fatalf("got %v want errQueryBoom", err)
	}
}

type failingQueryStore struct{}

var errQueryBoom = errors.New("query boom")

func (failingQueryStore) List(context.Context, terminalwork.ListQuery) (terminalwork.ListPage, error) {
	return terminalwork.ListPage{}, errQueryBoom
}

func TestMetricsSnapshotPaginatesBeyondOnePage(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 7, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID:         "m-page-300",
		DefaultPageSize: 256,
		MaxPageSize:     256,
		Now:             func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	const n = 300
	for i := range n {
		rec := terminalwork.WorkRecord{
			WorkID:         fmt.Sprintf("tw_page_%04d", i),
			SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: fmt.Sprintf("sk_page_%04d", i)},
			PayloadVersion: 1,
			Kind:           sdk.WorkKindSettleRequestProvider,
			State:          sdk.WorkStateIntent,
			ProviderID:     "quota",
			Lifecycle:      terminalwork.LifecycleCorrelation{RequestID: fmt.Sprintf("req-p-%d", i)},
			CreatedAt:      clock,
			UpdatedAt:      clock,
		}
		if err := store.AppendIntent(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		if err := store.PromotePending(context.Background(), terminalwork.PromotePendingCommand{
			WorkID: rec.WorkID,
			Now:    clock,
		}); err != nil {
			t.Fatal(err)
		}
	}
	obs := app.NewMetricsObserver(store, app.MetricsConfig{Clock: func() time.Time { return clock.Add(time.Hour) }})
	snap, err := obs.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Pending != n || snap.Backlog != n {
		t.Fatalf("pending=%d backlog=%d want %d (must paginate past MaxPageSize=256)", snap.Pending, snap.Backlog, n)
	}
}

func TestMetricsSnapshotDetectsCursorCycle(t *testing.T) {
	t.Parallel()
	obs := app.NewMetricsObserver(cyclingQueryStore{}, app.MetricsConfig{})
	_, err := obs.Snapshot(context.Background())
	if err == nil {
		t.Fatal("expected cursor-cycle/fault error")
	}
	if !errors.Is(err, app.ErrMetricsCursorFault) {
		t.Fatalf("err=%v want ErrMetricsCursorFault", err)
	}
}

type cyclingQueryStore struct{}

func (cyclingQueryStore) List(_ context.Context, q terminalwork.ListQuery) (terminalwork.ListPage, error) {
	// Always returns a non-empty page and the same next cursor → cycle.
	rec := terminalwork.WorkRecord{
		WorkID:     "tw_cycle",
		SourceKey:  terminalwork.SourceKey{IdentityVersion: 1, Key: "sk_cycle"},
		Kind:       sdk.WorkKindSettleRequestProvider,
		State:      sdk.WorkStatePending,
		ProviderID: "quota",
		Lifecycle:  terminalwork.LifecycleCorrelation{RequestID: "req-cycle"},
	}
	return terminalwork.ListPage{Records: []terminalwork.WorkRecord{rec}, Cursor: "stuck"}, nil
}

type recordingProcessMetrics struct {
	mu          sync.Mutex
	transitions [][3]string
	refreshes   int
}

func (r *recordingProcessMetrics) ObserveTransition(state, kind, providerID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transitions = append(r.transitions, [3]string{state, kind, providerID})
}

func (r *recordingProcessMetrics) RefreshAfterBatch(context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshes++
}

func (r *recordingProcessMetrics) snapshot() (transitions [][3]string, refreshes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	transitions = append([][3]string(nil), r.transitions...)
	return transitions, r.refreshes
}

func TestProcessDueObservesTransitionsAndRefreshes(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	obs := &recordingProcessMetrics{}
	ok := &fakeProvider{
		id: "prov-ok", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
	}
	retry := &fakeProvider{
		id: "prov-retry", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrProviderTimeout },
	}
	bad := &fakeProvider{
		id: "prov-bad", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		fn: func(context.Context, terminalwork.WorkRecord, string) error { return app.ErrInvalidPayload },
	}
	reg := app.NewRegistry()
	_ = reg.Register(ok)
	_ = reg.Register(retry)
	_ = reg.Register(bad)
	seedPending(t, store, clock, sampleRec("w-ok", "sk-ok", "prov-ok", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w-retry", "sk-retry", "prov-retry", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w-bad", "sk-bad", "prov-bad", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{Metrics: obs, ClaimLimit: 8})
	if err := p.ProcessDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	transitions, refreshes := obs.snapshot()
	if refreshes != 1 {
		t.Fatalf("RefreshAfterBatch calls=%d want 1", refreshes)
	}
	want := map[string]bool{
		"completed|settle_request_provider|prov-ok":          false,
		"retry|settle_request_provider|prov-retry":           false,
		"quarantined|settle_request_provider|prov-bad":       false,
		"validation_failed|settle_request_provider|prov-bad": false,
	}
	for _, tr := range transitions {
		key := tr[0] + "|" + tr[1] + "|" + tr[2]
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("missing transition %s in %v", k, transitions)
		}
	}
}

type failingClaimStore struct {
	app.WorkStore
}

func (f failingClaimStore) ClaimDue(context.Context, terminalwork.ClaimDueCommand) ([]terminalwork.WorkRecord, error) {
	return nil, errors.New("claim boom: secret=CLAIM_SECRET")
}

func TestProcessDueAcquireFailureObservesBoundedState(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 10, 8, 0, 0, time.UTC)}
	store := openStore(t, clock)
	obs := &recordingProcessMetrics{}
	entered := make(chan struct{}, 1)
	block := make(chan struct{})
	prov := &fakeProvider{
		id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1",
		enteredCh: entered,
		blockCh:   block,
	}
	reg := app.NewRegistry()
	_ = reg.Register(prov)
	seedPending(t, store, clock, sampleRec("w-acq-1", "sk-acq-1", "prov-a", sdk.WorkKindSettleRequestProvider))
	seedPending(t, store, clock, sampleRec("w-acq-2", "sk-acq-2", "prov-a", sdk.WorkKindSettleRequestProvider))
	p := newProc(t, store, reg, clock, app.Config{Metrics: obs, GlobalMax: 1, ClaimLimit: 2, PerProviderMax: 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.ProcessDue(ctx) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first invoke did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ProcessDue did not return")
	}
	close(block)
	transitions, _ := obs.snapshot()
	found := false
	for _, tr := range transitions {
		if tr[0] == app.TransitionAcquireFailed {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("want %s; got %v", app.TransitionAcquireFailed, transitions)
	}
}

func TestProcessDueClaimFailureObservesAndStillRefreshes(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 10, 5, 0, 0, time.UTC)}
	base := openStore(t, clock)
	obs := &recordingProcessMetrics{}
	reg := app.NewRegistry()
	_ = reg.Register(&fakeProvider{id: "prov-a", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, ver: "1"})
	p := newProc(t, failingClaimStore{WorkStore: base}, reg, clock, app.Config{Metrics: obs})
	err := p.ProcessDue(context.Background())
	if err == nil {
		t.Fatal("want claim error")
	}
	transitions, refreshes := obs.snapshot()
	if refreshes != 1 {
		t.Fatalf("RefreshAfterBatch calls=%d want 1 even on claim error", refreshes)
	}
	found := false
	for _, tr := range transitions {
		if tr[0] != app.TransitionClaimFailed {
			continue
		}
		found = true
		for _, part := range tr {
			if strings.Contains(part, "CLAIM_SECRET") {
				t.Fatalf("raw claim error leaked into observation: %v", tr)
			}
		}
	}
	if !found {
		t.Fatalf("want %s transition; got %v", app.TransitionClaimFailed, transitions)
	}
}

// Phase 4.5 RED/GREEN: bounded terminal-work queries, backlog/oldest-age metrics,
// operator-safe rows (requirements 8.9, 12.5–12.8; design D14).

func TestQueryServiceRejectsTooBroadAndUnsupported(t *testing.T) {
	t.Parallel()
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "q-too-broad"})
	if err != nil {
		t.Fatal(err)
	}
	svc := app.NewQueryService(store)
	_, err = svc.List(context.Background(), app.WorkQuery{Limit: 10})
	if !errors.Is(err, app.ErrQueryTooBroad) {
		t.Fatalf("got %v want ErrQueryTooBroad", err)
	}
	_, err = svc.List(context.Background(), app.WorkQuery{
		RequestID: "req-1",
		Class:     app.QueryClassFinancialProjection,
		Limit:     10,
	})
	if !errors.Is(err, app.ErrQueryUnsupported) {
		t.Fatalf("got %v want ErrQueryUnsupported", err)
	}
}

func TestQueryServiceReturnsSafeRowsWithoutRawContent(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 7, 18, 5, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "q-safe",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	secret := "RAW_PROMPT_DO_NOT_LEAK"
	rec := terminalwork.WorkRecord{
		WorkID:         "w-safe",
		SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: "sk-safe"},
		PayloadVersion: 1,
		Kind:           sdk.WorkKindSettleRequestProvider,
		State:          sdk.WorkStateIntent,
		ProviderID:     "prov-a",
		Lifecycle:      terminalwork.LifecycleCorrelation{RequestID: "req-safe", AttemptID: "att-1", TraceID: "tr-1"},
		Versions:       terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "prov-a", RatingID: "r1"},
		Payload:        []byte(`{"note":"` + secret + `"}`),
		Error:          terminalwork.BoundedError{Code: "outage", Message: "provider unavailable"},
	}
	if err := store.AppendIntent(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := store.PromotePending(context.Background(), terminalwork.PromotePendingCommand{WorkID: rec.WorkID, Now: clock}); err != nil {
		t.Fatal(err)
	}
	svc := app.NewQueryService(store)
	page, err := svc.List(context.Background(), app.WorkQuery{
		RequestID: "req-safe",
		Class:     app.QueryClassPendingTerminalWork,
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 1 {
		t.Fatalf("rows=%d want 1", len(page.Rows))
	}
	row := page.Rows[0]
	if row.WorkID != "w-safe" || row.State != sdk.WorkStatePending || row.ProviderID != "prov-a" {
		t.Fatalf("row=%+v", row)
	}
	if row.ErrorCode != "outage" {
		t.Fatalf("error_code=%q", row.ErrorCode)
	}
	encoded := row.WorkID + row.SourceKey + row.ProviderID + row.ErrorCode + row.Kind.String()
	if strings.Contains(encoded, secret) {
		t.Fatalf("raw content leaked into query row: %+v", row)
	}
	// Operator rows must not expose raw payload bytes.
	if len(row.Payload) != 0 {
		t.Fatalf("payload must be omitted from operator query rows, got %q", row.Payload)
	}
}

func TestMetricsSnapshotBacklogAndOldestAge(t *testing.T) {
	t.Parallel()
	old := time.Date(2026, 7, 18, 4, 0, 0, 0, time.UTC)
	now := time.Date(2026, 7, 18, 5, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "m-backlog",
		Now:     func() time.Time { return old },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"w1", "w2"} {
		rec := terminalwork.WorkRecord{
			WorkID:         id,
			SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: "sk-" + id},
			PayloadVersion: 1,
			Kind:           sdk.WorkKindSettleRequestProvider,
			State:          sdk.WorkStateIntent,
			ProviderID:     "prov-a",
			Lifecycle:      terminalwork.LifecycleCorrelation{RequestID: "req-m", AttemptID: "a", TraceID: "t"},
			Versions:       terminalwork.BoundVersions{GenerationID: "g1", ProviderID: "prov-a"},
			Payload:        []byte(`{}`),
		}
		if err := store.AppendIntent(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		if err := store.PromotePending(context.Background(), terminalwork.PromotePendingCommand{WorkID: rec.WorkID, Now: old.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	obs := app.NewMetricsObserver(store, app.MetricsConfig{Clock: func() time.Time { return now }})
	snap, err := obs.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Backlog != 2 {
		t.Fatalf("backlog=%d want 2", snap.Backlog)
	}
	if snap.OldestAge < time.Hour-time.Second || snap.OldestAge > time.Hour+time.Second {
		t.Fatalf("oldest_age=%s want ~1h", snap.OldestAge)
	}
	if snap.Pending != 2 || snap.Retrying != 0 || snap.Quarantined != 0 || snap.Completed != 0 {
		t.Fatalf("counts=%+v", snap)
	}
}
