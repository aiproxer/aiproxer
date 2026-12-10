package prefixreuse

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestStore_DefaultEntryPressurePreservesUnrelatedHistories(t *testing.T) {
	f := setup(t, nil, 512<<20, 128, time.Minute)
	f.start(t)
	old := f.stage(t, 1, "in-flight")
	for i := range 127 {
		name := fmt.Sprintf("session-%d", i)
		f.scope = Scope{Key: name, ALegID: name}
		f.seed(t, uint64(i+2), name)
	}
	if c, ok := f.s.StageHistory(t.Context(), input(129), []byte("new session")); ok {
		c.Discard()
		t.Fatal("overcommitted entry slots behind an unknown-scope stage")
	}
	if got := f.s.Stats(); got.Entries != 128 || got.Evicted != 0 || got.BudgetRefused != 1 {
		t.Fatalf("default entry pressure flushed unrelated histories: %+v", got)
	}
	for i := range 127 {
		name := fmt.Sprintf("session-%d", i)
		f.scope = Scope{Key: name, ALegID: name}
		lease := f.acquire(t, uint64(i+130))
		if got := string(lease.CopyHistory(t.Context(), input(uint64(i+130)))); got != name {
			t.Fatalf("unrelated history=%q want %q", got, name)
		}
		lease.Release()
	}
	old.Discard()
	next := f.stage(t, 300, "capacity restored")
	next.Discard()
}

func TestStore_ReservationEvictsOnlyReclaimableResources(t *testing.T) {
	for _, pressure := range []string{"local-entries", "process-entries", "local-bytes", "process-bytes"} {
		t.Run(pressure, func(t *testing.T) {
			localBytes, processBytes := int64(1<<20), int64(2<<20)
			localEntries, processEntries := 8, 8
			switch pressure {
			case "local-entries":
				localEntries = 3
			case "process-entries":
				processEntries = 3
			case "process-bytes":
				localBytes, processBytes = processBytes, localBytes
			}
			budget, err := NewBudget(processBytes, processEntries)
			if err != nil {
				t.Fatal(err)
			}
			f := setup(t, budget, localBytes, localEntries, time.Minute)
			f.start(t)
			old := f.stage(t, 1, "old")
			f.scope = Scope{Key: "one", ALegID: "one"}
			f.seed(t, 2, "history-one")
			f.scope = Scope{Key: "two", ALegID: "two"}
			f.seed(t, 3, "history-two")
			payload := []byte("pressure")
			bytePressure := pressure == "local-bytes" || pressure == "process-bytes"
			if bytePressure {
				payload = make([]byte, min(localBytes, processBytes-storeBytes)-f.b.Stats().Bytes-entryBytes-candidateBytes+1)
			}
			c, ok := f.s.StageHistory(t.Context(), input(4), payload)
			if bytePressure {
				if !ok || f.s.Stats().Evicted != 1 {
					t.Fatalf("byte pressure must reclaim idle payload: ok=%t stats=%+v", ok, f.s.Stats())
				}
				c.Discard()
			} else {
				if ok {
					c.Discard()
					t.Fatal("entry pressure discarded required watermarks")
				}
				if got := f.s.Stats(); got.Evicted != 0 || got.Entries != 3 {
					t.Fatalf("unproductive eviction destroyed idle histories: %+v", got)
				}
				for _, name := range []string{"one", "two"} {
					f.scope = Scope{Key: name, ALegID: name}
					lease := f.acquire(t, 5)
					if got := string(lease.CopyHistory(t.Context(), input(5))); got != "history-"+name {
						t.Fatalf("history after refusal=%q", got)
					}
					lease.Release()
				}
			}
			f.scope = Scope{Key: "one", ALegID: "one"}
			if f.s.Publish(t.Context(), old) {
				t.Fatal("resource-aware eviction allowed stale publication")
			}
			f.s.Close()
			if got := f.b.Stats(); got != (BudgetStats{}) {
				t.Fatalf("charges leaked: %+v", got)
			}
		})
	}
}

func TestStore_EvictionKeepsScopedWatermarkForOlderUnknownCandidates(t *testing.T) {
	f := setup(t, nil, 1<<20, 3, time.Minute)
	f.start(t)
	old := f.stage(t, 1, "old")
	f.seed(t, 2, "new-success")
	// Byte pressure evicts the only idle index, but its charged version
	// watermark cannot disappear until the older unknown-scope stage is gone.
	if c, ok := f.s.StageHistory(t.Context(), input(3), make([]byte, f.b.maxBytes-storeBytes-f.b.Stats().Bytes-entryBytes-candidateBytes+int64(len("new-success"))+1)); ok {
		c.Discard()
		t.Fatal("entry-count budget forgot an outstanding watermark")
	}
	if got := f.s.Stats(); got.Evicted != 1 || got.Entries != 2 {
		t.Fatalf("eviction accounting=%+v", got)
	}
	if f.s.Publish(t.Context(), old) {
		t.Fatal("eviction allowed stale candidate resurrection")
	}
	if got := f.s.Stats().Entries; got != 0 {
		t.Fatalf("drained watermark leaked: %d", got)
	}
}

func TestStore_DistinctSessionsKeepWatermarksUntilOldCandidateDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 32
		f := setup(t, nil, 1<<20, n+2, time.Hour)
		scopeFor := func(id RequestID) Scope {
			return Scope{Key: "owner/" + fmt.Sprint(id) + "/route", ALegID: "leg/" + fmt.Sprint(id)}
		}
		retired := map[string]bool{}
		f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
			id := b.Request
			if id == input(100).Request {
				id = input(2).Request
			}
			scope := scopeFor(id)
			return TurnReceipt{Binding: b, Scope: scope, Deadline: f.deadline}, !retired[scope.ALegID]
		}
		f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
			scope := scopeFor(in.Request)
			return ScopeProof{Request: in.Request, Generation: 1, Scope: scope, Deadline: f.deadline}, !retired[scope.ALegID]
		}
		f.start(t)
		old := f.stage(t, 100, "unknown-old-scope")
		for i := uint64(1); i <= n; i++ {
			f.seed(t, i, "x")
		}
		var pins []*Lease
		for i := uint64(1); i <= n; i += 2 {
			pins = append(pins, f.acquire(t, i))
			id := scopeFor(input(i).Request).ALegID
			retired[id] = true
			f.s.RetireALeg(id)
		}
		for _, pin := range pins {
			pin.Release()
		}
		if got := f.s.Stats(); got.Entries != n+1 || got.Retired != n/2 {
			t.Fatalf("distinct-session watermark accounting=%+v", got)
		}
		checked := map[string]bool{}
		f.alive = func(ctx context.Context, scope Scope) bool {
			if retired[scope.ALegID] || checked[scope.ALegID] {
				t.Error("Sweep checked a retired or duplicate row")
			}
			checked[scope.ALegID] = true
			return !retired[scope.ALegID]
		}
		f.s.Sweep(t.Context())
		if len(checked) != n/2 {
			t.Fatalf("live rows checked=%d, want %d", len(checked), n/2)
		}
		// Exceed the remaining bytes by more than every eligible watermark can
		// release, so eviction cannot make the oversized stage fit.
		overage := int64(n/2)*(segmentBytes+segmentPtrBytes+1) + 1
		if c, ok := f.s.StageHistory(t.Context(), input(101), make([]byte, f.b.maxBytes-storeBytes-f.b.Stats().Bytes-entryBytes-candidateBytes-segmentBytes-segmentPtrBytes+overage)); ok {
			c.Discard()
			t.Fatal("entry pressure discarded authoritative watermarks")
		}
		if got := f.s.Stats(); got.Evicted != n/2 || got.Entries != n+1 {
			t.Fatalf("evicted watermark accounting=%+v", got)
		}
		if f.s.Publish(t.Context(), old) {
			t.Fatal("old unknown-scope candidate resurrected an evicted success")
		}
		if got := f.s.Stats().Entries; got != 0 {
			t.Fatalf("drained distinct-session watermarks=%d", got)
		}
		f.s.Close()
		if got := f.b.Stats(); got != (BudgetStats{}) {
			t.Fatalf("distinct-session budget leaked: %+v", got)
		}
	})
}

func TestStore_SupersessionDropsObsoleteWatermarksAfterDelayedPins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 6, time.Hour)
		f.start(t)
		old := f.stage(t, 1, "old-unknown-scope")
		f.seed(t, 2, "first")
		first := f.acquire(t, 20)
		f.seed(t, 3, "second")
		second := f.acquire(t, 30)
		f.seed(t, 4, "evicted")
		filler := f.stage(t, 5, "filler")
		if c, ok := f.s.StageHistory(t.Context(), input(6), make([]byte, f.b.maxBytes-storeBytes-f.b.Stats().Bytes-entryBytes-candidateBytes+int64(len("evicted"))+1)); ok {
			c.Discard()
			t.Fatal("entry pressure forgot the latest success watermark")
		}
		if got := f.s.Stats(); got.Evicted != 1 || got.Entries != 5 {
			t.Fatalf("pre-replacement eviction=%+v", got)
		}
		filler.Discard()
		f.seed(t, 7, "latest")
		if got := f.s.Stats().Entries; got != 4 {
			t.Fatalf("superseded evicted watermark retained: %d entries", got)
		}
		if string(first.CopyHistory(t.Context(), ProbeInput{Request: first.request})) != "first" || string(second.CopyHistory(t.Context(), ProbeInput{Request: second.request})) != "second" {
			t.Fatal("supersession mutated delayed reader bytes")
		}
		before := f.b.Stats()
		first.Release()
		if got := f.b.Stats(); got.Entries != 3 || got.Bytes >= before.Bytes {
			t.Fatalf("first superseded pin did not discharge: %+v -> %+v", before, got)
		}
		second.Release()
		if got := f.s.Stats().Entries; got != 2 {
			t.Fatalf("superseded pin kept authoritative metadata: %d entries", got)
		}
		latest := f.acquire(t, 8)
		if got := string(latest.CopyHistory(t.Context(), ProbeInput{Request: latest.request})); got != "latest" {
			t.Fatalf("replacement history=%q", got)
		}
		latest.Release()
		fillers := []*Candidate{f.stage(t, 9, "a"), f.stage(t, 10, "b"), f.stage(t, 11, "c")}
		if c, ok := f.s.StageHistory(t.Context(), input(12), make([]byte, f.b.maxBytes-storeBytes-f.b.Stats().Bytes-entryBytes-candidateBytes+int64(len("latest"))+1)); ok {
			c.Discard()
			t.Fatal("latest eviction forgot its watermark behind the ancient stage")
		}
		for _, c := range fillers {
			c.Discard()
		}
		if f.s.Publish(t.Context(), old) {
			t.Fatal("ancient candidate published after superseded pins and latest index drained")
		}
		if got := f.s.Stats().Entries; got != 0 {
			t.Fatalf("supersession drain leaked %d entries", got)
		}
	})
}

func TestStore_ExpiredStageDoesNotKeepWatermark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 4, 5*time.Second)
		f.start(t)
		old := f.stage(t, 1, "expired-before-success")
		f.advance(4 * time.Second)
		f.seed(t, 2, "new-success")
		f.advance(time.Second)
		f.s.RetireALeg("leg")
		if got := f.s.Stats().Entries; got != 1 {
			t.Fatalf("expired stage prolonged watermark lifetime: %d entries", got)
		}
		if f.s.Publish(t.Context(), old) {
			t.Fatal("expired stage published without a Sweep")
		}
		if got := f.s.Stats().Entries; got != 0 {
			t.Fatalf("expired-stage drain retained %d entries", got)
		}
	})
}

func TestStore_IdleLRUEvictionNeverSelectsPinnedReader(t *testing.T) {
	f := setup(t, nil, 1<<20, 3, time.Hour)
	f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
		scope := Scope{Key: string(b.Request[:]), ALegID: "leg"}
		return TurnReceipt{Binding: b, Scope: scope, Deadline: f.deadline}, true
	}
	f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
		return ScopeProof{Request: in.Request, Generation: 1, Scope: Scope{Key: string(in.Request[:]), ALegID: "leg"}, Deadline: f.deadline}, true
	}
	f.start(t)
	f.seed(t, 1, "pinned-oldest")
	pinned := f.acquire(t, 1)
	f.advance(time.Second)
	f.seed(t, 2, "idle-older")
	f.advance(time.Second)
	f.seed(t, 3, "idle-newer")
	c := f.stage(t, 4, "replacement")
	if _, ok := f.s.Acquire(t.Context(), input(2)); ok {
		t.Fatal("oldest idle entry was not evicted")
	}
	if got := string(pinned.CopyHistory(t.Context(), ProbeInput{Request: pinned.request})); got != "pinned-oldest" {
		t.Fatalf("eviction invalidated live reader: %q", got)
	}
	newer := f.acquire(t, 3)
	newer.Release()
	c.Discard()
	pinned.Release()
	if got := f.s.Stats(); got.Evicted != 1 || got.Entries != 2 {
		t.Fatalf("LRU accounting=%+v", got)
	}
}

func TestStore_ConfirmationRetirementAndCandidateDiscardOverlap(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	f.seed(t, 1, "accepted")
	c := f.stage(t, 2, "candidate")
	entered, proceed := make(chan struct{}), make(chan struct{})
	f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
		close(entered)
		<-proceed
		return TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, true
	}
	done := make(chan bool, 1)
	go func() { done <- f.s.Publish(t.Context(), c) }()
	<-entered
	c.Discard()
	f.s.RetireALeg("leg")
	close(proceed)
	if <-done {
		t.Fatal("discarded/retired candidate published")
	}
	if got := f.s.Stats().Entries; got != 0 {
		t.Fatalf("discard overlap retained versions: %d", got)
	}
}

func TestStore_GenerationBudgetIsIndependentWithinProcessCeiling(t *testing.T) {
	b, _ := NewBudget(2<<20, 8)
	f := setup(t, b, 1<<20, 2, time.Minute)
	g := setup(t, b, 1<<20, 2, time.Minute)
	f.start(t)
	g.start(t)
	f.seed(t, 1, "first")
	g.seed(t, 2, "second")
	first := f.acquire(t, 3)
	second := g.acquire(t, 4)
	total := b.Stats()
	if total.Bytes != f.s.Stats().Bytes+g.s.Stats().Bytes || total.Entries != 2 {
		t.Fatalf("process charge did not sum generations: %+v", total)
	}
	f.s.Close()
	if got := string(second.CopyHistory(t.Context(), ProbeInput{Request: second.request})); got != "second" {
		t.Fatalf("retired other generation damaged active entry: %q", got)
	}
	first.Release()
	if b.Stats().Bytes != g.s.Stats().Bytes {
		t.Fatal("old pinned generation did not release its own charges")
	}
	second.Release()
	g.s.Close()
	if b.Stats() != (BudgetStats{}) {
		t.Fatal("process budget did not drain")
	}
}
