package prefixreuse

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type fixture struct {
	s        *Store
	b        *Budget
	nanos    atomic.Int64
	clock    func() time.Time
	allowed  atomic.Bool
	probes   atomic.Int64
	scope    Scope
	deadline time.Time
	probe    ScopeProbe
	confirm  TurnConfirmer
	alive    ScopeAlive
}

func input(n uint64) ProbeInput {
	var id RequestID
	binary.LittleEndian.PutUint64(id[:], n)
	return ProbeInput{Request: id}
}

func setup(t *testing.T, budget *Budget, bytes int64, entries int, ttl time.Duration) *fixture {
	t.Helper()
	f := &fixture{scope: Scope{Key: "owner/session/route", ALegID: "leg"}}
	f.nanos.Store(time.Unix(1700000000, 0).UnixNano())
	f.clock = func() time.Time { return time.Unix(0, f.nanos.Load()) }
	f.deadline = f.clock().Add(time.Hour)
	f.allowed.Store(true)
	if budget == nil {
		var err error
		budget, err = NewBudget(bytes, entries)
		if err != nil {
			t.Fatal(err)
		}
	}
	f.b = budget
	f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
		f.probes.Add(1)
		return ScopeProof{Request: in.Request, Generation: 1, Scope: f.scope, Deadline: f.deadline}, f.allowed.Load()
	}
	f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
		return TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, f.allowed.Load()
	}
	f.alive = func(context.Context, Scope) bool { return true }
	var err error
	f.s, err = NewStore(budget, Config{Generation: 1, Bytes: bytes, Entries: entries, IdleTTL: ttl, Now: func() time.Time { return f.clock() }}, func(ctx context.Context, in ProbeInput) (ScopeProof, bool) { return f.probe(ctx, in) }, func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) { return f.confirm(ctx, b) }, func(ctx context.Context, k Scope) bool { return f.alive(ctx, k) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.s.Close)
	return f
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	if !f.s.Start(t.Context()) {
		t.Fatal("active publication failed")
	}
}

func (f *fixture) stage(t *testing.T, n uint64, raw string) *Candidate {
	t.Helper()
	c, ok := f.s.StageHistory(t.Context(), input(n), []byte(raw))
	if !ok {
		t.Fatal("history reservation refused with available byte/count budget")
	}
	t.Cleanup(c.Discard)
	return c
}

func (f *fixture) seed(t *testing.T, n uint64, raw string) {
	t.Helper()
	if !f.s.Publish(t.Context(), f.stage(t, n, raw)) {
		t.Fatal("eligible confirmed successful candidate was not published")
	}
}

func (f *fixture) acquire(t *testing.T, n uint64) *Lease {
	t.Helper()
	l, ok := f.s.Acquire(t.Context(), input(n))
	if !ok {
		t.Fatal("authorized current entry was not acquired")
	}
	t.Cleanup(l.Release)
	return l
}
func (f *fixture) advance(d time.Duration) { f.nanos.Add(int64(d)) }

func TestStore_EveryAcquireRequiresFreshProof(t *testing.T) {
	f := setup(t, nil, 1<<20, 16, time.Minute)
	f.start(t)
	f.seed(t, 1, "original")
	l := f.acquire(t, 2)
	if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); got != "original" {
		t.Fatalf("history=%q", got)
	}
	l.Release()
	before := f.probes.Load()
	f.allowed.Store(false)
	if _, ok := f.s.Acquire(t.Context(), input(3)); ok {
		t.Fatal("revoked proof exposed retained history")
	}
	if f.probes.Load() != before+1 {
		t.Fatal("Acquire bypassed the bound current authorizer")
	}
	f.allowed.Store(true)
	original := f.probe
	for _, mutate := range []func(*ScopeProof){
		func(p *ScopeProof) { p.Request = input(99).Request },
		func(p *ScopeProof) { p.Generation = 2 },
		func(p *ScopeProof) { p.Deadline = f.clock() },
		func(p *ScopeProof) { p.Scope.Key = "another-owner" },
	} {
		f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
			p, ok := original(ctx, in)
			mutate(&p)
			return p, ok
		}
		if _, ok := f.s.Acquire(t.Context(), input(4)); ok {
			t.Fatal("mismatched/expired scope proof exposed history")
		}
	}
	f.probe = original
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := f.s.Acquire(ctx, input(5)); ok {
		t.Fatal("cancelled request acquired history")
	}
}

func TestStore_OutgoingDataLeavesNextStoreHeadroom(t *testing.T) {
	const payload = 4096
	limit := 2*storeBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + payload
	f := setup(t, nil, limit, 8, time.Minute)
	f.start(t)
	// Try the largest stage under the old accounting first. A bounded store
	// may decline it, but must then accept data below its metadata headroom.
	c, ok := f.s.StageHistory(t.Context(), input(1), make([]byte, payload+storeBytes-int64(len(f.scope.Key)+len(f.scope.ALegID))))
	if !ok {
		c = f.stage(t, 1, string(make([]byte, payload-len(f.scope.Key)-len(f.scope.ALegID))))
	}
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("publication refused")
	}
	before := f.b.Stats()
	next, err := NewStore(f.b, Config{Generation: 2, Bytes: limit, Entries: 8, IdleTTL: time.Minute}, f.probe, f.confirm, f.alive)
	if err != nil {
		t.Fatalf("outgoing idle data permanently denied replacement store: %v; charged=%+v limit=%d", err, before, limit)
	}
	t.Cleanup(next.Close)
	if got := f.b.Stats(); got.Bytes > limit || got.Bytes != before.Bytes+storeBytes {
		t.Fatalf("replacement metadata not strictly charged: before=%+v after=%+v", before, got)
	}
	f.s.Close()
	if !next.Start(t.Context()) {
		t.Fatal("replacement store unavailable after old closes")
	}
	stage, ok := next.StageHistory(t.Context(), input(2), []byte("new generation"))
	if !ok {
		t.Fatal("replacement failed to retain after outgoing quiesce")
	}
	stage.Discard()
	next.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("replacement leaked charges: %+v", got)
	}
}

func TestStore_ReservationsCoverPinnedAndOverlappingGenerations(t *testing.T) {
	// One store, staged version, 8 history bytes, scope and one reader;
	// the process ceiling also leaves one empty replacement store's headroom.
	limit := storeBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + 8 + int64(len("owner/session/routeleg")) + leaseBytes
	b, err := NewBudget(limit+storeBytes, 2)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, b, limit, 2, time.Minute)
	f.start(t)
	source := []byte("original")
	c, ok := f.s.StageHistory(t.Context(), input(1), source)
	if !ok {
		t.Fatal("exact-fit stage refused")
	}
	source[0] = 'X'
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("exact-fit publication refused")
	}
	l := f.acquire(t, 2)
	if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); got != "original" {
		t.Fatalf("caller input aliased: %q", got)
	}
	copy := l.CopyHistory(t.Context(), ProbeInput{Request: l.request})
	copy[0] = 'Y'
	if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); got != "original" {
		t.Fatalf("caller output aliased: %q", got)
	}
	if _, ok := f.s.StageHistory(t.Context(), input(3), bytes.Repeat([]byte("x"), 64)); ok {
		t.Fatal("pinned budget overcommitted")
	}
	charged := b.Stats()
	f.s.Close()
	if got := b.Stats(); got != charged {
		t.Fatalf("Close freed live pinned charges: %+v -> %+v", charged, got)
	}
	next, err := NewStore(b, Config{Generation: 2, Bytes: limit, Entries: 2, IdleTTL: time.Minute}, f.probe, f.confirm, f.alive)
	if err != nil {
		t.Fatalf("reserved replacement headroom unavailable: %v", err)
	}
	t.Cleanup(next.Close)
	if extra, err := NewStore(b, Config{Generation: 3, Bytes: limit, Entries: 2, IdleTTL: time.Minute}, f.probe, f.confirm, f.alive); err == nil {
		extra.Close()
		t.Fatal("additional generation metadata exceeded shared process budget")
	}
	next.Close()
	l.Release()
	l.Release()
	if got := b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("last reader leaked charge: %+v", got)
	}
	g := setup(t, b, limit, 2, time.Minute)
	g.start(t)
	g.seed(t, 4, "next")
	g.s.Close()
	if got := b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("drained generation charge=%+v", got)
	}
}

func TestStore_ReplacementIsImmutableAndOlderCandidateCannotWin(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	f.seed(t, 1, "one")
	l := f.acquire(t, 2)
	old := f.stage(t, 3, "out-of-order")
	newer := f.stage(t, 4, "new")
	if !f.s.Publish(t.Context(), newer) {
		t.Fatal("newer successful candidate refused")
	}
	if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); got != "one" {
		t.Fatalf("replacement mutated pinned history: %q", got)
	}
	if f.s.Publish(t.Context(), old) {
		t.Fatal("older overlapping candidate replaced later success")
	}
	fresh := f.acquire(t, 5)
	if got := string(fresh.CopyHistory(t.Context(), ProbeInput{Request: fresh.request})); got != "new" {
		t.Fatalf("latest=%q", got)
	}
	l.Release()
	fresh.Release()
	if got := f.s.Stats().Entries; got != 1 {
		t.Fatalf("obsolete versions retained: %d", got)
	}
}

func TestStore_FailedPublicationReleasesOnlyCandidate(t *testing.T) {
	for _, kind := range []string{"failed", "cancelled", "wrong-request", "wrong-version", "wrong-generation", "expired"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t, nil, 1<<20, 8, time.Minute)
			f.start(t)
			f.seed(t, 1, "accepted")
			before := f.b.Stats()
			c := f.stage(t, 2, "rejected")
			confirm := f.confirm
			f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
				r, ok := confirm(ctx, b)
				switch kind {
				case "failed":
					ok = false
				case "wrong-request":
					r.Binding.Request = input(9).Request
				case "wrong-version":
					r.Binding.Version++
				case "wrong-generation":
					r.Binding.Generation++
				case "expired":
					r.Deadline = f.clock()
				}
				return r, ok
			}
			ctx := t.Context()
			if kind == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if f.s.Publish(ctx, c) {
				t.Fatal("invalid terminal receipt was published")
			}
			c.Discard()
			if got := f.b.Stats(); got != before {
				t.Fatalf("rejected candidate charges: before=%+v after=%+v", before, got)
			}
			l := f.acquire(t, 3)
			if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); got != "accepted" {
				t.Fatalf("accepted index corrupted: %q", got)
			}
		})
	}
}

func TestStore_ExpiryNeverRefreshesOnProbe(t *testing.T) {
	for _, owner := range []time.Duration{0, 3 * time.Second, 20 * time.Second} {
		t.Run(fmt.Sprint(owner), func(t *testing.T) {
			f := setup(t, nil, 1<<20, 8, 5*time.Second)
			if owner == 0 {
				f.deadline = time.Time{}
			} else {
				f.deadline = f.clock().Add(owner)
			}
			f.start(t)
			f.seed(t, 1, "history")
			f.advance(2 * time.Second)
			l := f.acquire(t, 2)
			l.Release()
			if owner == 3*time.Second {
				f.advance(time.Second)
			} else {
				f.advance(3 * time.Second)
			}
			if _, ok := f.s.Acquire(t.Context(), input(3)); ok {
				t.Fatal("Acquire/probe extended idle or owner expiry")
			}
			f.s.Sweep(t.Context())
			if got := f.s.Stats().Entries; got != 0 {
				t.Fatalf("expired unpinned version retained: %d", got)
			}
		})
	}
	// Only the verifier's successful use, not a probe, can advance idle time;
	// it still cannot move the actual successful-turn owner deadline.
	f := setup(t, nil, 1<<20, 8, 5*time.Second)
	f.deadline = f.clock().Add(8 * time.Second)
	f.start(t)
	view := testView(`{"role":"user","content":"history"}`)
	seedDecoded(t, f, view, []DecodedItem{{SourceIndex: 0, Outcome: DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("history")}}}})
	l := f.acquire(t, 2)
	f.advance(4 * time.Second)
	if _, err := l.Verify(t.Context(), input(2), view); err != nil {
		t.Fatal(err)
	}
	l.Release()
	f.advance(2 * time.Second)
	l = f.acquire(t, 3)
	l.Release()
	f.advance(2 * time.Second)
	if _, ok := f.s.Acquire(t.Context(), input(4)); ok {
		t.Fatal("successful use moved owner deadline")
	}
}

func TestStore_SweepRotatesAtMost128Rows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 4<<20, 512, time.Hour)
		f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
			return TurnReceipt{Binding: b, Scope: Scope{Key: fmt.Sprint(b.Request), ALegID: fmt.Sprint(b.Request)}, Deadline: f.deadline}, true
		}
		f.start(t)
		for i := uint64(1); i <= 260; i++ {
			f.seed(t, i, "history")
		}
		checked := map[string]bool{}
		f.alive = func(ctx context.Context, k Scope) bool { checked[k.Key] = true; return true }
		f.s.Sweep(t.Context())
		if len(checked) != 128 {
			t.Fatalf("first tick checked %d rows, want 128", len(checked))
		}
		f.s.Sweep(t.Context())
		if len(checked) != 256 {
			t.Fatalf("second tick did not rotate: %d", len(checked))
		}
		f.s.Sweep(t.Context())
		if len(checked) != 260 {
			t.Fatalf("rotation missed rows: %d", len(checked))
		}
		f.alive = func(context.Context, Scope) bool { return false }
		f.s.Sweep(t.Context())
		if got := f.s.Stats().Entries; got != 132 {
			t.Fatalf("missing-session cleanup count=%d, want 132", got)
		}
		f.s.Sweep(t.Context())
		f.s.Sweep(t.Context())
		if got := f.s.Stats().Entries; got != 0 {
			t.Fatalf("missing sessions retained: %d", got)
		}
	})
}

func TestStore_RetirementAndCloseKeepPinsCharged(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	f.seed(t, 1, "history")
	l := f.acquire(t, 2)
	f.s.RetireALeg("unrelated")
	another := f.acquire(t, 3)
	another.Release()
	before := f.b.Stats()
	f.s.RetireALeg("leg")
	if _, ok := f.s.Acquire(t.Context(), input(4)); ok {
		t.Fatal("retired index was acquired")
	}
	if got := f.b.Stats(); got != before {
		t.Fatalf("retirement freed leased bytes: %+v -> %+v", before, got)
	}
	f.s.Retire()
	if f.s.Start(t.Context()) {
		t.Fatal("retired generation restarted")
	}
	if c, ok := f.s.StageHistory(t.Context(), input(99), []byte("retired")); ok {
		c.Discard()
		t.Fatal("retired generation staged history")
	}
	if _, ok := f.s.Acquire(t.Context(), input(5)); ok {
		t.Fatal("retired generation admitted reuse")
	}
	f.s.Close()
	f.s.Close()
	if got := l.CopyHistory(t.Context(), input(2)); got != nil {
		t.Fatalf("Close allowed a new retained read: %q", got)
	}
	l.Release()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("retired charge after last reader=%+v", got)
	}
	if _, ok := f.s.StageHistory(t.Context(), input(5), []byte("late")); ok {
		t.Fatal("closed generation staged history")
	}
	if f.s.Start(t.Context()) {
		t.Fatal("closed generation restarted")
	}
}

func TestStore_CloseAndRetirementWinInFlightAuthorityCalls(t *testing.T) {
	f := setup(t, nil, 1<<20, 16, time.Minute)
	f.start(t)
	f.seed(t, 1, "history")
	original := f.probe
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
		close(entered)
		<-proceed
		_ = f.s.Stats()
		return original(ctx, in)
	}
	acquired := make(chan bool, 1)
	go func() {
		l, ok := f.s.Acquire(t.Context(), input(2))
		if ok {
			l.Release()
		}
		acquired <- ok
	}()
	<-entered
	f.s.RetireALeg("leg")
	close(proceed)
	if <-acquired {
		t.Fatal("retirement lost to an in-flight lookup proof")
	}
	f.probe = original
	c := f.stage(t, 3, "candidate")
	entered, proceed = make(chan struct{}), make(chan struct{})
	f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
		close(entered)
		<-proceed
		_ = f.s.Stats()
		return TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, true
	}
	published := make(chan bool, 1)
	go func() { published <- f.s.Publish(t.Context(), c) }()
	<-entered
	f.s.Close()
	close(proceed)
	if <-published {
		t.Fatal("Close lost to in-flight confirmation")
	}
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("closed failed candidate retained charges: %+v", got)
	}
}

func TestStore_ConcurrentReadersReplacementAndDiscard(t *testing.T) {
	f := setup(t, nil, 4<<20, 256, time.Hour)
	f.start(t)
	f.seed(t, 1, "a")
	var wg sync.WaitGroup
	errs := make(chan string, 32)
	for range 16 {
		wg.Go(func() {
			for range 100 {
				if l, ok := f.s.Acquire(t.Context(), input(1000)); ok {
					raw := l.CopyHistory(t.Context(), ProbeInput{Request: l.request})
					if string(raw) != "a" && string(raw) != "b" {
						errs <- fmt.Sprintf("partial version %q", raw)
						l.Release()
						return
					}
					l.Release()
				}
			}
		})
	}
	wg.Go(func() {
		for n := uint64(2); n < 100; n++ {
			c, ok := f.s.StageHistory(t.Context(), input(n), []byte("b"))
			if ok {
				if n%2 == 0 {
					f.s.Publish(t.Context(), c)
				} else {
					c.Discard()
				}
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("concurrent lifetime leaked: %+v", got)
	}
}

func TestStore_LoopStartsOnlyAtPublishAndCloseJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 8, time.Hour)
		f.clock = time.Now
		f.deadline = time.Now().Add(time.Hour)
		calls := atomic.Int64{}
		f.alive = func(context.Context, Scope) bool { calls.Add(1); return true }
		if _, ok := f.s.StageHistory(t.Context(), input(1), []byte("premature")); ok {
			t.Fatal("compile-only store staged history")
		}
		<-time.After(time.Second)
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatal("constructor started expiry work")
		}
		f.start(t)
		f.seed(t, 1, "history")
		synctest.Wait()
		<-time.After(time.Second)
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatalf("published store loop calls=%d", calls.Load())
		}
		f.s.Close()
		before := calls.Load()
		<-time.After(2 * time.Second)
		synctest.Wait()
		if calls.Load() != before {
			t.Fatal("Close returned with expiry work still running")
		}
	})
}

func TestBudget_RejectsInvalidLimitsAndCheckedOverflow(t *testing.T) {
	if _, err := NewBudget(-1, 1); err == nil {
		t.Fatal("negative byte budget accepted")
	}
	if _, err := NewBudget(1, -1); err == nil {
		t.Fatal("negative entry budget accepted")
	}
	if _, ok := checkedAdd(math.MaxInt64, 1); ok {
		t.Fatal("reservation overflow accepted")
	}
	b, _ := NewBudget(1<<20, 8)
	probe := func(context.Context, ProbeInput) (ScopeProof, bool) { return ScopeProof{}, false }
	confirm := func(context.Context, CandidateBinding) (TurnReceipt, bool) { return TurnReceipt{}, false }
	alive := func(context.Context, Scope) bool { return false }
	for _, cfg := range []Config{{Generation: 1, Bytes: -1, Entries: 1}, {Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Second - 1}, {Generation: 0, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Second}} {
		s, err := NewStore(b, cfg, probe, confirm, alive)
		if s != nil {
			s.Close()
		}
		if err == nil {
			t.Fatal("invalid store limits accepted")
		}
	}
	s, err := NewStore(b, Config{}, nil, nil, nil)
	if err != nil || s != nil || b.Stats() != (BudgetStats{}) {
		t.Fatal("disabled store consumed resources")
	}
}
