package prefixreuse

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingReaderAt struct {
	src io.ReaderAt
	n   atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.src.ReadAt(p, off)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingReaderAt) Reset() { c.n.Store(0) }

func historyText(items ...string) string { return strings.Join(items, "") }

func (e *entry) allItems() []DecodedItem {
	out := make([]DecodedItem, 0, e.itemCount())
	for _, seg := range e.segs {
		for _, item := range seg.items {
			out = append(out, item.decoded)
		}
	}
	return out
}

// stageVerified mirrors the production caller: pin the verified base, stage
// the delta when possible, otherwise stage the ordinary full copy.
func stageVerified(ctx context.Context, s *Store, l *Lease, in ProbeInput, current HistoryView, decoded []DecodedItem) (*Candidate, bool) {
	if l != nil {
		if base, ok := l.Base(); ok {
			defer base.Release()
			if c, ok := s.StageDecodedFrom(ctx, in, current, decoded, base); ok {
				return c, true
			}
		}
	}
	return s.StageDecoded(ctx, in, current, decoded)
}

func TestStore_DeltaStagingChargesSharedSegmentsOnce(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"user","content":"bravo"}`
	items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), items[:1])
	before := f.b.Stats().Bytes
	lease := f.acquire(t, 2)
	current := testView(a, b)
	if _, err := lease.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	cand, ok := stageVerified(t.Context(), f.s, lease, input(2), current, items)
	if !ok {
		t.Fatal("delta staging refused")
	}
	suffixData, ok := decodedBytes(items[1:], 1)
	if !ok {
		t.Fatal("suffix charge")
	}
	suffixData += int64(len(b))
	entryMeta := segmentBytes + 2*segmentPtrBytes
	if got := f.b.Stats().Bytes - before; got != entryBytes+candidateBytes+leaseBytes+suffixData+entryMeta {
		t.Fatalf("candidate charge=%d want suffix and entry metadata %d", got, suffixData+entryMeta)
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}
	lease.Release()
	if got := f.b.Stats().Bytes - before; got != suffixData+segmentBytes+segmentPtrBytes {
		t.Fatalf("shared prefix charged again: extra=%d want %d", got, suffixData+segmentBytes+segmentPtrBytes)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("aligned release leaked charges: %+v", got)
	}
}

func TestLease_StageDecodedReadsOnlyAppendedSuffix(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	const d = `{"role":"user","content":"delta"}`
	base := testView(a, b, c)
	decoded := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo"), messageItem(2, "charlie")}
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, base, decoded)
	l := f.acquire(t, 2)
	current := testView(a, b, c, d)
	counted := &countingReaderAt{src: current.Source}
	current.Source = counted
	if got, err := l.Verify(t.Context(), input(2), current); err != nil || len(got.Items) != 3 {
		t.Fatalf("prefix=%d err=%v", len(got.Items), err)
	}
	counted.Reset()
	want := append(decoded, messageItem(3, "delta"))
	cand, ok := stageVerified(t.Context(), f.s, l, input(2), current, want)
	if !ok {
		t.Fatal("verified appended turn refused staging")
	}
	t.Cleanup(cand.Discard)
	if got := counted.n.Load(); got != int64(len(d)) {
		t.Fatalf("appended-turn staging read %d source bytes, want only the %d suffix bytes", got, len(d))
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}
	next := f.acquire(t, 3)
	if got := string(next.CopyHistory(t.Context(), ProbeInput{Request: next.request})); got != historyText(a, b, c, d) {
		t.Fatalf("staged history=%q", got)
	}
	got, err := next.Verify(t.Context(), input(3), current)
	if err != nil || len(got.Items) != 4 || !reflect.DeepEqual(got.Items, want) || got.RetainedSourceCount != 4 || got.SourceCount != 4 {
		t.Fatalf("prefix=%+v err=%v", got, err)
	}
}

func TestLease_StageDecodedMatchesFullCopyWhenPrefixChanged(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a, b), []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")})
	l := f.acquire(t, 2)
	changed := strings.Replace(a, "alpha", "ALPHA", 1)
	current := testView(changed, b, c)
	decoded := []DecodedItem{messageItem(0, "ALPHA"), messageItem(1, "bravo"), messageItem(2, "charlie")}
	if got, err := l.Verify(t.Context(), input(2), current); err != nil || len(got.Items) != 0 {
		t.Fatalf("prefix=%d err=%v", len(got.Items), err)
	}
	cand, ok := stageVerified(t.Context(), f.s, l, input(2), current, decoded)
	if !ok {
		t.Fatal("changed history refused staging")
	}
	t.Cleanup(cand.Discard)
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}
	next := f.acquire(t, 3)
	if got := string(next.CopyHistory(t.Context(), ProbeInput{Request: next.request})); got != historyText(changed, b, c) {
		t.Fatalf("staged history=%q", got)
	}
	got, err := next.Verify(t.Context(), input(3), current)
	if err != nil || !reflect.DeepEqual(got.Items, decoded) {
		t.Fatalf("prefix=%+v err=%v", got.Items, err)
	}
}

func TestLease_StageDecodedReusesOnlyWholeSegments(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	const edited = `{"role":"assistant","content":"BRAVO"}`
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	first := f.acquire(t, 2)
	appended := testView(a, b, c)
	base := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo"), messageItem(2, "charlie")}
	if _, err := first.Verify(t.Context(), input(2), appended); err != nil {
		t.Fatal(err)
	}
	cand, ok := stageVerified(t.Context(), f.s, first, input(2), appended, base)
	if !ok || !f.s.Publish(t.Context(), cand) {
		t.Fatal("first append refused")
	}
	// The published entry chains two segments: one item and two items.
	chain := f.acquire(t, 3)
	if got := len(chain.entry.segs); got != 2 {
		t.Fatalf("chain depth=%d want 2", got)
	}
	current := testView(a, edited, c)
	counted := &countingReaderAt{src: current.Source}
	current.Source = counted
	got, err := chain.Verify(t.Context(), input(3), current)
	if err != nil || len(got.Items) != 1 {
		t.Fatalf("prefix=%d err=%v", len(got.Items), err)
	}
	counted.Reset()
	decoded := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "BRAVO"), messageItem(2, "charlie")}
	staged, ok := stageVerified(t.Context(), f.s, chain, input(3), current, decoded)
	if !ok {
		t.Fatal("partially verified history refused staging")
	}
	t.Cleanup(staged.Discard)
	// Only the single matched segment is reused, so the edited item plus the
	// appended item are read again; the exact bytes must match a full decode.
	if want := int64(len(edited) + len(c)); counted.n.Load() != want {
		t.Fatalf("partial staging read %d bytes, want %d", counted.n.Load(), want)
	}
	if !f.s.Publish(t.Context(), staged) {
		t.Fatal("publication refused")
	}
	next := f.acquire(t, 4)
	if got := string(next.CopyHistory(t.Context(), ProbeInput{Request: next.request})); got != historyText(a, edited, c) {
		t.Fatalf("staged history=%q", got)
	}
}

func TestLease_StageDecodedFlattensAtChainBound(t *testing.T) {
	items := make([]string, maxSegments+3)
	decoded := make([]DecodedItem, len(items))
	for i := range items {
		items[i] = fmt.Sprintf(`{"role":"user","content":"m%02d"}`, i)
		decoded[i] = messageItem(i, items[i])
	}
	f := setup(t, nil, 1<<22, 16, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(items[0]), decoded[:1])
	flattened := 0
	for n := 2; n <= len(items); n++ {
		l := f.acquire(t, uint64(n))
		current := testView(items[:n]...)
		counted := &countingReaderAt{src: current.Source}
		current.Source = counted
		if got, err := l.Verify(t.Context(), input(uint64(n)), current); err != nil || len(got.Items) != n-1 {
			t.Fatalf("turn %d prefix=%d err=%v", n, len(got.Items), err)
		}
		counted.Reset()
		cand, ok := stageVerified(t.Context(), f.s, l, input(uint64(n)), current, decoded[:n])
		if !ok {
			t.Fatalf("turn %d refused staging", n)
		}
		if got := counted.n.Load(); got != int64(len(items[n-1])) {
			t.Fatalf("turn %d staged %d source bytes, want the %d suffix bytes", n, got, len(items[n-1]))
		}
		if depth := len(cand.entry.segs); depth > maxSegments {
			t.Fatalf("turn %d chain depth=%d exceeds %d", n, depth, maxSegments)
		} else if depth == 1 && n > 2 {
			flattened++
		}
		if !f.s.Publish(t.Context(), cand) {
			t.Fatalf("turn %d publication refused", n)
		}
		l.Release()
	}
	if flattened == 0 {
		t.Fatal("chain never flattened at the bound")
	}
	final := f.acquire(t, 999)
	if got := string(final.CopyHistory(t.Context(), ProbeInput{Request: final.request})); got != historyText(items...) {
		t.Fatalf("flattened history=%q", got)
	}
	got, err := final.Verify(t.Context(), input(999), testView(items...))
	if err != nil || !reflect.DeepEqual(got.Items, decoded) {
		t.Fatalf("flattened items=%+v err=%v", got.Items, err)
	}
	final.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("chain/flatten leaked charges: %+v", got)
	}
}

func TestLease_SharedSegmentsAreNeverMutated(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	const d = `{"role":"user","content":"delta"}`
	base := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo"), messageItem(2, "charlie")}
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a, b, c), base)
	l := f.acquire(t, 2)
	current := testView(a, b, c, d)
	decoded := append(append([]DecodedItem(nil), base...), messageItem(3, "delta"))
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	cand, ok := stageVerified(t.Context(), f.s, l, input(2), current, decoded)
	if !ok {
		t.Fatal("staging refused")
	}
	snapshot := string(l.entry.cloneRaw())
	retained := l.entry.allItems()
	for range 8 {
		other, ok := stageVerified(t.Context(), f.s, l, input(2), current, decoded)
		if !ok {
			t.Fatal("sibling staging refused")
		}
		other.Discard()
	}
	if got := string(l.entry.cloneRaw()); got != snapshot {
		t.Fatalf("leased entry mutated: %q -> %q", snapshot, got)
	}
	if got := l.entry.allItems(); !reflect.DeepEqual(got, retained) {
		t.Fatalf("leased items mutated: %+v", got)
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}
	if got := string(l.entry.cloneRaw()); got != snapshot {
		t.Fatalf("publication mutated the leased prefix: %q", got)
	}
	got, err := l.Verify(t.Context(), input(2), current)
	if err != nil || !reflect.DeepEqual(got.Items, base) {
		t.Fatalf("post-publication verify=%+v err=%v", got.Items, err)
	}
	// The candidate is independently discardable: dropping the newer published
	// entry must not disturb the still-leased base.
	l.Release()
	if got := string(f.stage(t, 3, "unrelated").entry.cloneRaw()); got != "unrelated" {
		t.Fatalf("candidate backing aliased published base: %q", got)
	}
}

func TestLease_ConcurrentStagingNeverMutatesVerifiedPrefix(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	base := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	f := setup(t, nil, 1<<20, 32, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a, b), base)
	want := historyText(a, b)
	var counter atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 4 {
		wg.Go(func() {
			for range 20 {
				current := testView(a, b, fmt.Sprintf(`{"role":"user","content":"turn-%d"}`, counter.Add(1)))
				l, ok := f.s.Acquire(t.Context(), input(1000))
				if !ok {
					continue
				}
				if got, err := l.Verify(t.Context(), input(1000), current); err != nil || !reflect.DeepEqual(got.Items, base) {
					errs <- fmt.Sprintf("prefix=%+v err=%v", got.Items, err)
					l.Release()
					return
				}
				if got := string(l.CopyHistory(t.Context(), input(1000))); !strings.HasPrefix(got, want) {
					errs <- fmt.Sprintf("partial retained history %q", got)
					l.Release()
					return
				}
				staged, ok := stageVerified(t.Context(), f.s, l, input(1000), current, append(base, messageItem(2, "suffix")))
				l.Release()
				if ok {
					staged.Discard()
				}
			}
		})
	}
	wg.Go(func() {
		for i := uint64(2); i < 12; i++ {
			current := testView(a, b, fmt.Sprintf(`{"role":"user","content":"publish-%d"}`, i))
			l, ok := f.s.Acquire(t.Context(), input(2000+i))
			if !ok {
				continue
			}
			if _, err := l.Verify(t.Context(), input(2000+i), current); err != nil {
				l.Release()
				continue
			}
			staged, ok := stageVerified(t.Context(), f.s, l, input(2000+i), current, append(base, messageItem(2, "publish")))
			l.Release()
			if ok {
				f.s.Publish(t.Context(), staged)
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	l := f.acquire(t, 3000)
	if got := string(l.CopyHistory(t.Context(), ProbeInput{Request: l.request})); !strings.HasPrefix(got, want) {
		t.Fatalf("published history lost verified prefix: %q", got)
	}
}

func BenchmarkStageDecodedAppendedTurn(b *testing.B) {
	const messages, payload = 172, 12 << 10
	items := make([]string, messages)
	decoded := make([]DecodedItem, messages)
	for i := range items {
		text := fmt.Sprintf(`{"role":"user","content":"%s-%04d"}`, strings.Repeat("x", payload), i)
		items[i] = text
		decoded[i] = messageItem(i, text)
	}
	base := testView(items[:messages-1]...)
	full := testView(items...)
	for _, mode := range []string{"stage-delta", "verify+stage-delta", "verify+stage-full-copy", "stage-full-copy"} {
		b.Run(mode, func(b *testing.B) {
			s, budget := benchmarkStore(b)
			defer s.Close()
			seed, ok := s.StageDecoded(b.Context(), input(1), base, decoded[:messages-1])
			if !ok || !s.Publish(b.Context(), seed) {
				b.Fatal("seed refused")
			}
			counted := &countingReaderAt{src: full.Source}
			full.Source = counted
			var lease *Lease
			if mode != "stage-full-copy" {
				lease, ok = s.Acquire(b.Context(), input(2))
				if !ok {
					b.Fatal("acquire refused")
				}
				defer lease.Release()
				if got, err := lease.Verify(b.Context(), input(2), full); err != nil || len(got.Items) != messages-1 {
					b.Fatalf("prefix=%d err=%v", len(got.Items), err)
				}
			}
			var stagedBytes int64
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				counted.Reset()
				switch mode {
				case "stage-full-copy":
					c, ok := s.StageDecoded(b.Context(), input(2), full, decoded)
					if !ok {
						b.Fatal("staging refused")
					}
					c.Discard()
				case "verify+stage-full-copy":
					if got, err := lease.Verify(b.Context(), input(2), full); err != nil || len(got.Items) != messages-1 {
						b.Fatalf("prefix=%d err=%v", len(got.Items), err)
					}
					counted.Reset()
					c, ok := s.StageDecoded(b.Context(), input(2), full, decoded)
					if !ok {
						b.Fatal("staging refused")
					}
					c.Discard()
				case "verify+stage-delta":
					if got, err := lease.Verify(b.Context(), input(2), full); err != nil || len(got.Items) != messages-1 {
						b.Fatalf("prefix=%d err=%v", len(got.Items), err)
					}
					counted.Reset()
					fallthrough
				case "stage-delta":
					delta, ok := lease.Base()
					if !ok {
						b.Fatal("base pin refused")
					}
					c, ok := s.StageDecodedFrom(b.Context(), input(2), full, decoded, delta)
					delta.Release()
					if !ok {
						b.Fatal("staging refused")
					}
					c.Discard()
				default:
					b.Fatalf("unknown mode %q", mode)
				}
				stagedBytes += counted.n.Load()
			}
			if budget.Stats().Bytes == 0 {
				b.Fatal("benchmark store lost its budget")
			}
			b.ReportMetric(float64(stagedBytes)/float64(b.N), "stageSrcB/op")
		})
	}
}

func benchmarkStore(b *testing.B) (*Store, *Budget) {
	b.Helper()
	scope := Scope{Key: "owner/session/route", ALegID: "leg"}
	deadline := time.Now().Add(time.Hour)
	budget, err := NewBudget(64<<20, 64)
	if err != nil {
		b.Fatal(err)
	}
	s, err := NewStore(budget, Config{Generation: 1, Bytes: 64 << 20, Entries: 64, IdleTTL: time.Minute, Now: time.Now},
		func(_ context.Context, in ProbeInput) (ScopeProof, bool) {
			return ScopeProof{Request: in.Request, Generation: 1, Scope: scope, Deadline: deadline}, true
		},
		func(_ context.Context, binding CandidateBinding) (TurnReceipt, bool) {
			return TurnReceipt{Binding: binding, Scope: scope, Deadline: deadline}, true
		},
		func(context.Context, Scope) bool { return true })
	if err != nil {
		b.Fatal(err)
	}
	if !s.Start(b.Context()) {
		s.Close()
		b.Fatal("start refused")
	}
	return s, budget
}
