package prefixreuse

import (
	"testing"
	"time"
	"unsafe"
)

// TestStageChargesSegmentMetadataExactly pins the retained segment header and
// pointer slot into the reservation: a one-byte-short budget must refuse.
func TestStageChargesSegmentMetadataExactly(t *testing.T) {
	item := messageItem(0, "payload")
	data, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data += 2 // raw `{}`
	meta := int64(unsafe.Sizeof(segment{})) + int64(unsafe.Sizeof((*segment)(nil)))
	limit := storeBytes + entryBytes + candidateBytes + meta + data
	budget, err := NewBudget(limit+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, limit, 4, time.Minute)
	f.start(t)
	c, ok := f.s.StageDecoded(t.Context(), input(1), testView(`{}`), []DecodedItem{item})
	if !ok {
		t.Fatal("exact segment metadata reservation refused")
	}
	if got := f.b.Stats().Bytes; got != limit {
		t.Fatalf("charged=%d want exact reservation %d", got, limit)
	}
	c.Discard()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("discard leaked segment metadata: %+v", got)
	}
	short, err := NewBudget(limit-1+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	g := setup(t, short, limit-1, 4, time.Minute)
	g.start(t)
	if _, ok := g.s.StageDecoded(t.Context(), input(1), testView(`{}`), []DecodedItem{item}); ok {
		t.Fatal("one byte short still accepted the segment metadata charge")
	}
	g.s.Close()
	if got := g.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("refused staging leaked charges: %+v", got)
	}
}

// TestLeaseBasePinIsChargedAndBounded pins the verified-base reservation: the
// exact remaining budget admits one pin and refuses a second.
func TestLeaseBasePinIsChargedAndBounded(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	item := messageItem(0, "alpha")
	data, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data += int64(len(a))
	meta := int64(unsafe.Sizeof(segment{})) + int64(unsafe.Sizeof((*segment)(nil)))
	pinBytes := int64(unsafe.Sizeof(VerifiedBase{})) + maxSegments*int64(unsafe.Sizeof((*segment)(nil)))
	seedPeak := storeBytes + entryBytes + candidateBytes + meta + data
	steady := seedPeak - candidateBytes + int64(len("owner/session/route")+len("leg"))
	limit := steady + leaseBytes + pinBytes
	budget, err := NewBudget(limit+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, limit, 4, time.Minute)
	f.start(t)
	c, ok := f.s.StageDecoded(t.Context(), input(1), testView(a), []DecodedItem{item})
	if !ok {
		t.Fatal("seed refused")
	}
	if got := f.b.Stats().Bytes; got != seedPeak {
		t.Fatalf("seed charge=%d want %d", got, seedPeak)
	}
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("publication refused")
	}
	if got := f.b.Stats().Bytes; got != steady {
		t.Fatalf("published charge=%d want %d", got, steady)
	}
	l := f.acquire(t, 2)
	if got := f.b.Stats().Bytes; got != steady+leaseBytes {
		t.Fatalf("lease charge=%d want %d", got, steady+leaseBytes)
	}
	view := testView(a)
	if _, err := l.Verify(t.Context(), input(2), view); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("pin refused with exact remaining budget")
	}
	if got := f.b.Stats().Bytes; got != limit {
		t.Fatalf("pin charge=%d want %d", got, limit)
	}
	if _, ok := l.Base(); ok {
		t.Fatal("second pin fit without remaining budget")
	}
	if got := f.b.Stats().Bytes; got != limit {
		t.Fatalf("refused pin changed the ledger: %d", got)
	}
	pin.Release()
	if got := f.b.Stats().Bytes; got != steady+leaseBytes {
		t.Fatalf("pin release stranded charges: %d", got)
	}
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("pin path leaked charges: %+v", got)
	}
}

// TestLeasePinReleasedAfterClose keeps Close a linearization boundary for pins:
// the entry is collected first, so the pin alone keeps the segment charged and
// its release must also free the empty store's base reservation.
func TestLeasePinReleasedAfterClose(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	item := messageItem(0, "alpha")
	data, ok := decodedBytes([]DecodedItem{item}, 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data += int64(len(a))
	f := setup(t, nil, 1<<20, 4, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{item})
	l := f.acquire(t, 2)
	view := testView(a)
	if _, err := l.Verify(t.Context(), input(2), view); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("pin refused")
	}
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{Bytes: storeBytes + segmentBytes + data + verifiedBaseBytes}) {
		t.Fatalf("post-Close retained=%+v want only the pin's segment and reservation", got)
	}
	pin.Release()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("post-Close pin release leaked charges: %+v", got)
	}
}

// TestStageIdenticalReplayReservesExactSegmentMetadata pins the adopt path's
// peak reservation against a two-segment chain: the replay reserves the adopted
// pointer slots only, never the header of a suffix segment it does not keep.
func TestStageIdenticalReplayReservesExactSegmentMetadata(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	firstData, ok := decodedBytes(items[:1], 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	suffixData, ok := decodedBytes(items[1:], 1)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data1 := firstData + int64(len(a))
	data2 := suffixData + int64(len(b))
	scope := int64(len("owner/session/route") + len("leg"))
	steady1 := storeBytes + entryBytes + segmentBytes + segmentPtrBytes + data1 + scope
	steady2 := steady1 + segmentBytes + segmentPtrBytes + data2
	limit := steady2 + leaseBytes + verifiedBaseBytes + entryBytes + candidateBytes + 2*segmentPtrBytes
	budget, err := NewBudget(limit+storeBytes, 8)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, limit, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), items[:1])
	if got := f.b.Stats().Bytes; got != steady1 {
		t.Fatalf("seed charge=%d want %d", got, steady1)
	}
	l := f.acquire(t, 2)
	current := testView(a, b)
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	cand, ok := stageVerified(t.Context(), f.s, l, input(2), current, items)
	if !ok {
		t.Fatal("appended turn refused the exact two-segment plan")
	}
	l.Release()
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("appended publication refused")
	}
	if got := f.b.Stats().Bytes; got != steady2 {
		t.Fatalf("two-segment steady charge=%d want %d", got, steady2)
	}
	l = f.acquire(t, 3)
	if _, err := l.Verify(t.Context(), input(3), current); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("replay pin refused")
	}
	cand, ok = f.s.StageDecodedFrom(t.Context(), input(3), current, items, pin)
	if !ok {
		t.Fatal("identical replay refused the exact adopted-metadata reservation")
	}
	pin.Release()
	l.Release()
	if depth := len(cand.entry.segs); depth != 2 {
		t.Fatalf("replay chain depth=%d want the two adopted segments", depth)
	}
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("replay publication refused")
	}
	if got := f.b.Stats().Bytes; got != steady2 {
		t.Fatalf("replay grew the ledger: %d want %d", got, steady2)
	}
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("replay leaked charges: %+v", got)
	}
}

// TestStageSharedReservationRefusesBeforeCaptureIO: a refused share must not
// read or clone the current capture. The shared pointer slots belong to the same
// reservation as the suffix segment, before fillSuffix.
func TestStageSharedReservationRefusesBeforeCaptureIO(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	firstData, ok := decodedBytes(items[:1], 0)
	if !ok {
		t.Fatal("decoded bytes")
	}
	suffixData, ok := decodedBytes(items[1:], 1)
	if !ok {
		t.Fatal("decoded bytes")
	}
	data1 := firstData + int64(len(a))
	data2 := suffixData + int64(len(b))
	scope := int64(len("owner/session/route") + len("leg"))
	steady1 := storeBytes + entryBytes + segmentBytes + segmentPtrBytes + data1 + scope
	// Room for the suffix segment and its own slot, but not for the one shared
	// slot: only a combined up-front reservation refuses before the capture read.
	limit := steady1 + leaseBytes + verifiedBaseBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + data2
	budget, err := NewBudget(limit+storeBytes, 8)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, limit, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), items[:1])
	l := f.acquire(t, 2)
	current := testView(a, b)
	counted := &countingReaderAt{src: current.Source}
	current.Source = counted
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("pin refused")
	}
	counted.Reset()
	if cand, ok := f.s.StageDecodedFrom(t.Context(), input(2), current, items, pin); ok {
		cand.Discard()
		t.Fatal("shared staging fit without reserving its pointer slots")
	}
	if got := counted.n.Load(); got != 0 {
		t.Fatalf("refused shared staging read %d capture bytes before the reservation", got)
	}
	pin.Release()
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("refused share leaked charges: %+v", got)
	}
}

// TestStageIdenticalReplayAdoptsVerifiedSegments: an unchanged replay adopts the
// verified segments, adds no empty suffix segment and does not grow the ledger.
func TestStageIdenticalReplayAdoptsVerifiedSegments(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	items := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	view := testView(a, b)
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, view, items)
	before := f.b.Stats().Bytes
	for replay := uint64(0); replay < 3; replay++ {
		req := input(10 + replay)
		l := f.acquire(t, 10+replay)
		prefix, err := l.Verify(t.Context(), req, view)
		if err != nil || len(prefix.Items) != len(items) {
			t.Fatalf("replay %d verify: %d %v", replay, len(prefix.Items), err)
		}
		pin, ok := l.Base()
		if !ok {
			t.Fatalf("replay %d pin refused", replay)
		}
		cand, ok := f.s.StageDecodedFrom(t.Context(), req, view, items, pin)
		pin.Release()
		l.Release()
		if !ok {
			t.Fatalf("replay %d staging refused", replay)
		}
		if depth := len(cand.entry.segs); depth != 1 {
			t.Fatalf("replay %d chain depth=%d want the adopted segment alone", replay, depth)
		}
		if !f.s.Publish(t.Context(), cand) {
			t.Fatalf("replay %d publication refused", replay)
		}
		if got := f.b.Stats().Bytes; got != before {
			t.Fatalf("replay %d grew the ledger: %d want %d", replay, got, before)
		}
	}
	next := f.acquire(t, 20)
	if got := string(next.CopyHistory(t.Context(), ProbeInput{Request: next.request})); got != historyText(a, b) {
		t.Fatalf("adopted history=%q", got)
	}
	next.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("adoption leaked charges: %+v", got)
	}
}
