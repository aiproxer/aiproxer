package prefixreuse

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

// setupRetained mirrors setup but binds a retained sub-ceiling and an optional
// cache-owned slab ledger. A nil ledger keeps the heap-only path.
func setupRetained(t *testing.T, processBytes, retainedBytes int64, ledger *spill.Ledger, entries int, ttl time.Duration) *fixture {
	t.Helper()
	f := &fixture{scope: Scope{Key: "owner/session/route", ALegID: "leg"}}
	f.nanos.Store(time.Unix(1700000000, 0).UnixNano())
	f.clock = func() time.Time { return time.Unix(0, f.nanos.Load()) }
	f.deadline = f.clock().Add(time.Hour)
	f.allowed.Store(true)
	budget, err := NewBudgetWithRetained(processBytes, retainedBytes, entries)
	if err != nil {
		t.Fatal(err)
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
	cfg := Config{Generation: 1, Bytes: processBytes, Entries: entries, IdleTTL: ttl, RetainedLedger: ledger, Now: func() time.Time { return f.clock() }}
	f.s, err = NewStore(budget, cfg, func(ctx context.Context, in ProbeInput) (ScopeProof, bool) { return f.probe(ctx, in) }, func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) { return f.confirm(ctx, b) }, func(ctx context.Context, k Scope) bool { return f.alive(ctx, k) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.s.Close)
	return f
}

func retainedLedger(t *testing.T, limit int64) *spill.Ledger {
	t.Helper()
	if limit == 0 {
		return spill.NewLedger()
	}
	ledger, err := spill.NewLedgerWithOptions(spill.Options{BudgetBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	return ledger
}

func slabRounded(n int64) int64 {
	return (n + spill.SlabSize - 1) / spill.SlabSize * spill.SlabSize
}

func retainedCharge(t *testing.T, rawLen int64) int64 {
	t.Helper()
	charge, ok := spill.RetainedGroupCharge(rawLen)
	if !ok {
		t.Fatal("retained charge refused")
	}
	return charge
}

func bigItemJSON(fill int) string {
	return `{"role":"user","content":"` + strings.Repeat("x", fill) + `"}`
}

func TestBudget_RetainedSubCeilingValidation(t *testing.T) {
	if _, err := NewBudgetWithRetained(-1, 0, 1); err == nil {
		t.Fatal("negative process budget accepted")
	}
	if _, err := NewBudgetWithRetained(1<<20, -1, 1); err == nil {
		t.Fatal("negative retained budget accepted")
	}
	if _, err := NewBudgetWithRetained(1<<20, 0, -1); err == nil {
		t.Fatal("negative entry budget accepted")
	}
	legacy, err := NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy.Stats(); got.RetainedBytes != 0 {
		t.Fatalf("legacy budget retained=%d want zero (heap-only)", got.RetainedBytes)
	}
	b, err := NewBudgetWithRetained(1<<20, 5, 8)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("new retained budget not empty: %+v", got)
	}
}

func TestRetainedBacking_StageDecodesIntoSlabGroup(t *testing.T) {
	const fill = 200_000
	raw := bigItemJSON(fill)
	item := messageItem(0, strings.Repeat("x", fill))
	charge := retainedCharge(t, int64(len(raw)))
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	decodedHeap, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	c, ok := f.s.StageDecoded(t.Context(), input(1), testView(raw), []DecodedItem{item})
	if !ok {
		t.Fatal("backed staging refused")
	}
	t.Cleanup(c.Discard)
	seg := c.entry.segs[0]
	if seg.raw != nil || seg.group == nil {
		t.Fatalf("raw backed by heap copy: raw=%v group=%v", seg.raw != nil, seg.group != nil)
	}
	if seg.group.Len() != int64(len(raw)) || seg.retained != charge {
		t.Fatalf("group len=%d retained=%d charge=%d", seg.group.Len(), seg.retained, charge)
	}
	if used, _, _ := ledger.Stats(); used != slabRounded(int64(len(raw))) {
		t.Fatalf("ledger used=%d want slab-rounded %d", used, slabRounded(int64(len(raw))))
	}
	wantPeak := storeBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + decodedHeap + charge
	if got := f.b.Stats(); got.Bytes != wantPeak || got.RetainedBytes != charge {
		t.Fatalf("peak charges=%+v want bytes=%d retained=%d", got, wantPeak, charge)
	}
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("backed publication refused")
	}
	l := f.acquire(t, 2)
	got, err := l.Verify(t.Context(), input(2), testView(raw))
	if err != nil || len(got.Items) != 1 || got.Items[0].Message.Parts[0].Text != strings.Repeat("x", fill) {
		t.Fatalf("verify=%+v err=%v", got.Items, err)
	}
	if hist := l.CopyHistory(t.Context(), input(2)); !bytes.Equal(hist, []byte(raw)) {
		t.Fatalf("CopyHistory len=%d want exact raw %d", len(hist), len(raw))
	}
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("backed entry leaked charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("backed entry leaked slabs: used=%d", used)
	}
}

func TestRetainedBacking_ZeroOrUnboundKeepsHeapPath(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	item := messageItem(0, "alpha")
	data, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data += int64(len(a))
	want := storeBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + data

	// Zero retained sub-ceiling with a ledger bound: heap only, never extents.
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 1<<20, 0, ledger, 8, time.Minute)
	f.start(t)
	c, ok := f.s.StageDecoded(t.Context(), input(1), testView(a), []DecodedItem{item})
	if !ok {
		t.Fatal("heap staging refused under zero retained budget")
	}
	if seg := c.entry.segs[0]; seg.raw == nil || seg.group != nil {
		t.Fatal("zero retained budget produced a cache extent")
	}
	if got := f.b.Stats(); got.Bytes != want || got.RetainedBytes != 0 {
		t.Fatalf("heap charges=%+v want bytes=%d retained=0", got, want)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("zero retained budget touched the slab ledger: used=%d", used)
	}
	c.Discard()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("heap path leaked: %+v", got)
	}

	// Retained budget without a bound ledger: still heap only.
	g := setupRetained(t, 1<<20, 1<<20, nil, 8, time.Minute)
	g.start(t)
	c, ok = g.s.StageDecoded(t.Context(), input(1), testView(a), []DecodedItem{item})
	if !ok {
		t.Fatal("heap staging refused without a ledger")
	}
	if seg := c.entry.segs[0]; seg.raw == nil || seg.group != nil {
		t.Fatal("unbound ledger produced a cache extent")
	}
	if got := g.b.Stats(); got.Bytes != want || got.RetainedBytes != 0 {
		t.Fatalf("unbound charges=%+v want bytes=%d retained=0", got, want)
	}
	c.Discard()
	g.s.Close()
	if got := g.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("unbound path leaked: %+v", got)
	}
}

func TestRetainedBacking_BothCeilingsEnforced(t *testing.T) {
	raw := bigItemJSON(1000)
	item := messageItem(0, strings.Repeat("x", 1000))
	charge := retainedCharge(t, int64(len(raw)))
	decodedHeap, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	// Retained sub-ceiling one byte short refuses even with process room.
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 32<<20, charge-1, ledger, 8, time.Minute)
	f.start(t)
	if c, ok := f.s.StageDecoded(t.Context(), input(1), testView(raw), []DecodedItem{item}); ok {
		c.Discard()
		t.Fatal("stage fit under the retained sub-ceiling")
	}
	if got := f.b.Stats(); got.Bytes != storeBytes || got.RetainedBytes != 0 {
		t.Fatalf("retained refusal changed charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("retained refusal acquired slabs: used=%d", used)
	}
	if got := f.s.Stats().BudgetRefused; got == 0 {
		t.Fatal("retained refusal not counted")
	}
	f.s.Close()

	// Process ceiling one byte short refuses even with retained room.
	stageTotal := entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + decodedHeap + charge
	ledger2 := retainedLedger(t, 0)
	g := setupRetained(t, storeBytes+stageTotal-1, 32<<20, ledger2, 8, time.Minute)
	g.start(t)
	if c, ok := g.s.StageDecoded(t.Context(), input(1), testView(raw), []DecodedItem{item}); ok {
		c.Discard()
		t.Fatal("stage fit under the process ceiling")
	}
	if got := g.b.Stats(); got.Bytes > storeBytes || got.RetainedBytes != 0 {
		t.Fatalf("process refusal left charges: %+v", got)
	}
	if used, _, _ := ledger2.Stats(); used != 0 {
		t.Fatalf("process refusal acquired slabs: used=%d", used)
	}
	g.s.Close()
	if got := g.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("process refusal leaked: %+v", got)
	}
}

func TestRetainedBacking_LedgerExhaustionDeclinesWithoutCharge(t *testing.T) {
	const small = `{"role":"user","content":"alpha"}`
	ledger := retainedLedger(t, spill.SlabSize)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(small), []DecodedItem{messageItem(0, "alpha")})
	steady := f.b.Stats()
	if steady.RetainedBytes == 0 {
		t.Fatal("seed did not charge the retained sub-ceiling")
	}
	raw := bigItemJSON(200_000)
	item := messageItem(0, strings.Repeat("x", 200_000))
	if c, ok := f.s.StageDecoded(t.Context(), input(2), testView(raw), []DecodedItem{item}); ok {
		c.Discard()
		t.Fatal("stage fit in an exhausted slab ledger")
	}
	if got := f.b.Stats(); got != steady {
		t.Fatalf("ledger refusal changed charges: %+v -> %+v", steady, got)
	}
	if used, _, _ := ledger.Stats(); used != spill.SlabSize {
		t.Fatalf("ledger refusal changed slab use: %d", used)
	}
	l := f.acquire(t, 3)
	if got := string(l.CopyHistory(t.Context(), input(3))); got != small {
		t.Fatalf("published entry damaged by refusal: %q", got)
	}
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("exhaustion path leaked: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("exhaustion path leaked slabs: %d", used)
	}
}

// TestRetainedBacking_StageDecodedFromSlabDeclineKeepsBaseRefs proves a
// slab-ledger decline in the delta (shareStaged) path leaves charges, base
// segment refs and slabs exactly as before the call, so releasing the base
// and closing the store drains to zero.
func TestRetainedBacking_StageDecodedFromSlabDeclineKeepsBaseRefs(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	ledger := retainedLedger(t, spill.SlabSize)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	if used, _, _ := ledger.Stats(); used != spill.SlabSize {
		t.Fatalf("seed ledger used=%d want one slab %d", used, spill.SlabSize)
	}
	rawBig := bigItemJSON(200_000)
	current := testView(a, rawBig)
	decoded := []DecodedItem{messageItem(0, "alpha"), messageItem(1, strings.Repeat("x", 200_000))}
	l := f.acquire(t, 2)
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	base, ok := l.Base()
	if !ok {
		t.Fatal("verified base pin refused")
	}
	steady := f.b.Stats()
	steadyRefs := base.segs[0].refs
	if c, ok := f.s.StageDecodedFrom(t.Context(), input(2), current, decoded, base); ok {
		c.Discard()
		t.Fatal("delta stage fit in an exhausted slab ledger")
	}
	if got := f.b.Stats(); got != steady {
		t.Fatalf("slab decline changed charges: %+v -> %+v", steady, got)
	}
	if got := base.segs[0].refs; got != steadyRefs {
		t.Fatalf("slab decline leaked a base segment ref: refs=%d want steady %d", got, steadyRefs)
	}
	if used, _, _ := ledger.Stats(); used != spill.SlabSize {
		t.Fatalf("slab decline changed slab use: %d", used)
	}
	if got := string(l.CopyHistory(t.Context(), input(2))); got != a {
		t.Fatalf("decline damaged the verified entry: %q", got)
	}
	base.Release()
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("decline path leaked charges after drain: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("decline path leaked slabs after drain: used=%d", used)
	}
}

func TestRetainedBacking_FaultedCancelledAndPanickingStageUnwinds(t *testing.T) {
	const small = `{"role":"user","content":"alpha"}`
	for _, fault := range []string{"read", "cancel", "panic"} {
		t.Run(fault, func(t *testing.T) {
			ledger := retainedLedger(t, 0)
			f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
			f.start(t)
			seedDecoded(t, f, testView(small), []DecodedItem{messageItem(0, "alpha")})
			steady := f.b.Stats()
			rawBig := bigItemJSON(200_000)
			items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, strings.Repeat("x", 200_000))}
			view := testView(small, rawBig)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			base := view.Source
			calls := atomic.Int64{}
			view.Source = readAtFunc(func(p []byte, off int64) (int, error) {
				if off >= view.Spans[1].Offset {
					switch fault {
					case "read":
						return 0, io.ErrUnexpectedEOF
					case "cancel":
						cancel()
						return 0, ctx.Err()
					case "panic":
						panic("reader fault")
					}
				}
				calls.Add(1)
				return base.ReadAt(p, off)
			})
			func() {
				defer func() {
					if fault == "panic" && recover() == nil {
						t.Error("fixture did not exercise reader panic")
					}
				}()
				if c, ok := f.s.StageDecoded(ctx, input(2), view, items); ok {
					c.Discard()
					t.Fatal("faulted stage produced a candidate")
				}
			}()
			if got := f.b.Stats(); got != steady {
				t.Fatalf("%s fault leaked charges: %+v -> %+v", fault, steady, got)
			}
			if used, _, _ := ledger.Stats(); used != spill.SlabSize {
				t.Fatalf("%s fault stranded slabs: used=%d want seed slab %d", fault, used, spill.SlabSize)
			}
			l := f.acquire(t, 3)
			if got := string(l.CopyHistory(t.Context(), input(3))); got != small {
				t.Fatalf("published entry damaged by fault: %q", got)
			}
			l.Release()
			f.s.Close()
			if got := f.b.Stats(); got != (BudgetStats{}) {
				t.Fatalf("%s fault leaked after close: %+v", fault, got)
			}
			if used, _, _ := ledger.Stats(); used != 0 {
				t.Fatalf("%s fault leaked slabs after close: %d", fault, used)
			}
		})
	}
}

// TestRetainedBacking_EarlyRequestCloseMidStage proves a request session
// closing during the during-turn copy discards cleanly: no candidate, no
// retained charges, no slab leak, and no cache handle escapes.
func TestRetainedBacking_EarlyRequestCloseMidStage(t *testing.T) {
	raw := bigItemJSON(200_000)
	item := messageItem(0, strings.Repeat("x", 200_000))
	array := "[" + raw + "]"
	requestLedger, err := spill.NewLedgerWithOptions(spill.Options{BudgetBytes: 8 << 20, ThresholdBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	session := spill.NewSession(requestLedger, slog.Default())
	extent, err := session.StoreCapture(bytes.NewReader([]byte(array)), int64(len(array)))
	if err != nil || extent == nil {
		t.Fatalf("capture: extent=%v err=%v", extent, err)
	}
	reader, err := extent.Open()
	if err != nil {
		t.Fatal(err)
	}
	at, ok := reader.(io.ReaderAt)
	if !ok {
		t.Fatal("capture reader lacks ReadAt")
	}
	closed := atomic.Bool{}
	source := readAtFunc(func(p []byte, off int64) (int, error) {
		if closed.Load() {
			return 0, io.ErrClosedPipe
		}
		n, err := at.ReadAt(p, off)
		if n > 0 && !closed.CompareAndSwap(false, true) {
			return n, err
		}
		if n > 0 {
			// The request owner ends its session after the first copied chunk.
			session.Close()
		}
		return n, err
	})
	view := HistoryView{Source: source, Size: int64(len(array)), Spans: []jsonshape.Span{{Offset: 1, Length: int64(len(raw))}}, Present: true}

	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	if c, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item}); ok {
		c.Discard()
		t.Fatal("stage survived the request session closing mid-copy")
	}
	if !closed.Load() {
		t.Fatal("fixture never closed the request session")
	}
	if got := f.b.Stats(); got.Bytes != storeBytes || got.RetainedBytes != 0 {
		t.Fatalf("early close left charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("early close stranded cache slabs: used=%d", used)
	}
	_ = reader.Close()
	session.Close()
	if used, _, _ := requestLedger.Stats(); used != 0 {
		t.Fatalf("request slabs leaked: used=%d", used)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("early close leaked: %+v", got)
	}
}

func TestRetainedBacking_PinnedBaseSurvivesRetirementAndClose(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 1<<20, 1<<20, ledger, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	l := f.acquire(t, 2)
	view := testView(a)
	if _, err := l.Verify(t.Context(), input(2), view); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("base pin refused")
	}
	steady := f.b.Stats()
	if steady.RetainedBytes == 0 {
		t.Fatal("seed did not charge retained bytes")
	}
	f.s.RetireALeg("leg")
	if got := f.b.Stats(); got != steady {
		t.Fatalf("retirement released pinned extents: %+v -> %+v", steady, got)
	}
	l.Release()
	if got := f.b.Stats(); got.RetainedBytes != steady.RetainedBytes {
		t.Fatalf("base pin did not keep extents after lease release: %+v", got)
	}
	f.s.Close()
	if got := f.b.Stats(); got.RetainedBytes != steady.RetainedBytes {
		t.Fatalf("store close released base-pinned extents: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used == 0 {
		t.Fatal("store close released base-pinned slabs")
	}
	pin.Release()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("last pin drain leaked charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("last pin drain leaked slabs (double close?): used=%d", used)
	}
	pin.Release()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("second pin release double-released: %+v", got)
	}
}

func TestRetainedBacking_EvictionReleasesSlabs(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"user","content":"bravo"}`
	charge := retainedCharge(t, int64(len(a)))
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 32<<20, charge, ledger, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	c, ok := f.s.StageDecoded(t.Context(), input(2), testView(b), []DecodedItem{messageItem(0, "bravo")})
	if !ok {
		t.Fatal("evicting stage refused")
	}
	if got := f.s.Stats().Evicted; got != 1 {
		t.Fatalf("evicted=%d want the idle seed entry", got)
	}
	if used, _, _ := ledger.Stats(); used != spill.SlabSize {
		t.Fatalf("ledger used=%d want only the replacement slab", used)
	}
	if got := f.b.Stats(); got.RetainedBytes != charge {
		t.Fatalf("retained=%d want one group charge %d", got.RetainedBytes, charge)
	}
	if l, ok := f.s.Acquire(t.Context(), input(2)); ok {
		l.Release()
		t.Fatal("evicted seed entry still acquirable")
	}
	c.Discard()
	if got := f.b.Stats(); got.RetainedBytes != 0 {
		t.Fatalf("discard left retained charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("discard left slabs: used=%d", used)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("eviction path leaked: %+v", got)
	}
}

func TestRetainedBacking_SharedSuffixAndFlattenCycles(t *testing.T) {
	items := make([]string, maxSegments+3)
	decoded := make([]DecodedItem, len(items))
	for i := range items {
		items[i] = bigItemJSON(3000 + i)
		decoded[i] = messageItem(i, strings.Repeat("x", 3000+i))
	}
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 64<<20, 64<<20, ledger, 32, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(items[0]), decoded[:1])
	if seg := f.s.head.segs[0]; seg.raw != nil || seg.group == nil {
		t.Fatal("seed segment is not slab-backed")
	}
	flattened := false
	for n := 2; n <= len(items); n++ {
		l := f.acquire(t, uint64(n))
		current := testView(items[:n]...)
		if got, err := l.Verify(t.Context(), input(uint64(n)), current); err != nil || len(got.Items) != n-1 {
			t.Fatalf("turn %d prefix=%d err=%v", n, len(got.Items), err)
		}
		cand, ok := stageVerified(t.Context(), f.s, l, input(uint64(n)), current, decoded[:n])
		if !ok {
			t.Fatalf("turn %d backed staging refused", n)
		}
		if depth := len(cand.entry.segs); depth > maxSegments {
			t.Fatalf("turn %d chain depth=%d exceeds %d", n, depth, maxSegments)
		} else if depth == 1 && n > 2 {
			flattened = true
		}
		for _, seg := range cand.entry.segs {
			if seg.group == nil || seg.raw != nil {
				t.Fatalf("turn %d has a heap-backed segment in a backed store", n)
			}
		}
		if !f.s.Publish(t.Context(), cand) {
			t.Fatalf("turn %d publication refused", n)
		}
		l.Release()
	}
	if !flattened {
		t.Fatal("chain never flattened under backing")
	}
	final := f.acquire(t, 999)
	if got := string(final.CopyHistory(t.Context(), input(999))); got != historyText(items...) {
		t.Fatalf("flattened backed history mismatch len=%d", len(got))
	}
	got, err := final.Verify(t.Context(), input(999), testView(items...))
	if err != nil || len(got.Items) != len(decoded) {
		t.Fatalf("flattened verify=%d err=%v", len(got.Items), err)
	}
	for i := range decoded {
		if got.Items[i].Message.Parts[0].Text != strings.Repeat("x", 3000+i) {
			t.Fatalf("flattened item %d text mismatch", i)
		}
	}
	final.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("share/flatten leaked charges: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("share/flatten leaked slabs: used=%d", used)
	}
}

func TestRetainedBacking_VerifyMismatchKeepsColdContract(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"user","content":"bravo"}`
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 1<<20, 1<<20, ledger, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	steady := f.b.Stats()
	l := f.acquire(t, 2)
	changed := strings.Replace(a, "alpha", "ALPHA", 1)
	got, err := l.Verify(t.Context(), input(2), testView(changed))
	if err != nil || len(got.Items) != 0 {
		t.Fatalf("changed prefix matched=%d err=%v want cold zero", len(got.Items), err)
	}
	got, err = l.Verify(t.Context(), input(2), testView(a, b))
	if err != nil || len(got.Items) != 1 {
		t.Fatalf("appended prefix matched=%d err=%v want 1", len(got.Items), err)
	}
	l.Release()
	if got := f.b.Stats(); got.RetainedBytes != steady.RetainedBytes {
		t.Fatalf("mismatch handling changed retained charges: %+v -> %+v", steady, got)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("mismatch path leaked: %+v", got)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("mismatch path leaked slabs: %d", used)
	}
}
