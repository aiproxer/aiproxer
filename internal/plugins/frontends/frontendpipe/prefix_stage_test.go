package frontendpipe

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func stageTestView(items ...string) prefixreuse.HistoryView {
	raw := "[" + strings.Join(items, ",") + "]"
	spans := make([]jsonshape.Span, len(items))
	offset := int64(1)
	for i, item := range items {
		spans[i] = jsonshape.Span{Offset: offset, Length: int64(len(item))}
		offset += int64(len(item)) + 1
	}
	return prefixreuse.HistoryView{Source: strings.NewReader(raw), Size: int64(len(raw)), Spans: spans, Present: true}
}

func stageTestItems(items ...string) []prefixreuse.DecodedItem {
	out := make([]prefixreuse.DecodedItem, len(items))
	for i, item := range items {
		out[i] = prefixreuse.DecodedItem{SourceIndex: i, Outcome: prefixreuse.DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(item)}}}
	}
	return out
}

func stageTestStore(t *testing.T) *prefixreuse.Store {
	t.Helper()
	return stageTestStoreBudget(t, 1<<20, 1<<20, 8)
}

func stageTestStoreBudget(t *testing.T, budgetBytes, limit int64, entries int) *prefixreuse.Store {
	t.Helper()
	budget, err := prefixreuse.NewBudget(budgetBytes, entries)
	if err != nil {
		t.Fatal(err)
	}
	scope := prefixreuse.Scope{Key: "owner/session/route", ALegID: "leg"}
	store, err := prefixreuse.NewStore(budget, prefixreuse.Config{Generation: 1, Bytes: limit, Entries: entries, IdleTTL: time.Minute},
		func(_ context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
			return prefixreuse.ScopeProof{Request: in.Request, Generation: 1, Scope: scope}, true
		},
		func(_ context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
			return prefixreuse.TurnReceipt{Binding: b, Scope: scope}, true
		},
		func(context.Context, prefixreuse.Scope) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	return store
}

func stageTestPublish(t *testing.T, store *prefixreuse.Store, in prefixreuse.ProbeInput, view prefixreuse.HistoryView, items []prefixreuse.DecodedItem) {
	t.Helper()
	c, ok := store.StageDecoded(t.Context(), in, view, items)
	if !ok {
		t.Fatal("seed staging refused")
	}
	if !store.Publish(t.Context(), c) {
		t.Fatal("seed publication refused")
	}
}

func stageTestVerify(t *testing.T, store *prefixreuse.Store, in prefixreuse.ProbeInput, view prefixreuse.HistoryView) prefixreuse.VerifiedPrefix {
	t.Helper()
	lease, ok := store.Acquire(t.Context(), in)
	if !ok {
		t.Fatal("acquire refused")
	}
	prefix, err := lease.Verify(t.Context(), in, view)
	lease.Release()
	if err != nil {
		t.Fatal(err)
	}
	return prefix
}

func stageTestPin(t *testing.T, store *prefixreuse.Store, in prefixreuse.ProbeInput, view prefixreuse.HistoryView) *prefixreuse.VerifiedBase {
	t.Helper()
	lease, ok := store.Acquire(t.Context(), in)
	if !ok {
		t.Fatal("acquire refused")
	}
	if _, err := lease.Verify(t.Context(), in, view); err != nil {
		t.Fatal(err)
	}
	pin, ok := lease.Base()
	lease.Release()
	if !ok {
		t.Fatal("verified base pin refused")
	}
	return pin
}

// TestPrefixStage_RefusedDeltaFallsBackToFullCopy: when the pin cannot be
// adopted, staging must still succeed from the current capture. The pin is
// withdrawn before the fallback so its reservation cannot compete with the copy.
func TestPrefixStage_RefusedDeltaFallsBackToFullCopy(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	store := stageTestStore(t)
	in := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{2}}
	seedView := stageTestView(a, b)
	stageTestPublish(t, store, in, seedView, stageTestItems("alpha", "bravo"))
	prefix := stageTestVerify(t, store, in, seedView)
	pin := stageTestPin(t, store, in, seedView)
	current := stageTestView(a, b, c)
	// The pin covers the two seed spans; the three-span capture cannot reuse it.
	items := stageTestItems("alpha", "bravo", "charlie")
	request := &prefixHTTPRequest{}
	request.stage(t.Context(), httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store}}, in, current, &Decoded{Call: &aipapi.Call{}}, items, prefix, pin)
	if request.candidate == nil {
		t.Fatal("refused delta did not fall back to full staging")
	}
	if !store.Publish(t.Context(), request.candidate) {
		t.Fatal("fallback publication refused")
	}
	lease, ok := store.Acquire(t.Context(), in)
	if !ok {
		t.Fatal("fallback entry not acquirable")
	}
	if got := string(lease.CopyHistory(t.Context(), in)); got != strings.Join([]string{a, b, c}, "") {
		t.Fatalf("fallback history=%q", got)
	}
	lease.Release()
	store.Close()
	if got := store.Stats(); got.Bytes != 0 || got.Entries != 0 {
		t.Fatalf("store leaked after close: %+v", got)
	}
}

// TestPrefixStage_ReleasesPinBeforeFallbackReservation sizes the store to the
// exact released-pin fallback peak: with the pin still charged the full copy
// cannot fit, so moving the release after the fallback makes the delta lossy.
func TestPrefixStage_ReleasesPinBeforeFallbackReservation(t *testing.T) {
	const a = `{"role":"user","content":"alpha"}`
	const b = `{"role":"assistant","content":"bravo"}`
	const c = `{"role":"user","content":"charlie"}`
	in := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{2}}
	other := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{9}}
	seedView := stageTestView(a, b)
	seedItems := stageTestItems("alpha", "bravo")
	fullView := stageTestView(a, b, c)
	fullItems := stageTestItems("alpha", "bravo", "charlie")

	// Measure the exact ledger of the released-pin fallback on an unbounded store.
	probe := stageTestStore(t)
	empty := probe.Stats().Bytes
	stageTestPublish(t, probe, in, seedView, seedItems)
	lease, ok := probe.Acquire(t.Context(), in)
	if !ok {
		t.Fatal("probe acquire refused")
	}
	if _, err := lease.Verify(t.Context(), in, seedView); err != nil {
		t.Fatal(err)
	}
	pin, ok := lease.Base()
	if !ok {
		t.Fatal("probe pin refused")
	}
	pin.Release()
	fallback, ok := probe.StageDecoded(t.Context(), other, fullView, fullItems)
	if !ok {
		t.Fatal("probe fallback refused")
	}
	limit := probe.Stats().Bytes
	fallback.Discard()
	lease.Release()
	probe.Close()

	store := stageTestStoreBudget(t, limit+empty, limit, 8)
	stageTestPublish(t, store, in, seedView, seedItems)
	lease, ok = store.Acquire(t.Context(), in)
	if !ok {
		t.Fatal("acquire refused")
	}
	prefix, err := lease.Verify(t.Context(), in, seedView)
	if err != nil {
		t.Fatal(err)
	}
	pin, ok = lease.Base()
	if !ok {
		t.Fatal("pin refused")
	}
	// Hold the lease so the published entry cannot be evicted to make room.
	request := &prefixHTTPRequest{}
	request.stage(t.Context(), httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store}}, other, fullView, &Decoded{Call: &aipapi.Call{}}, fullItems, prefix, pin)
	if request.candidate == nil {
		t.Fatal("refused delta could not fall back: pin was not withdrawn before the full copy")
	}
	request.candidate.Discard()
	lease.Release()
	store.Close()
	if got := store.Stats(); got.Bytes != 0 || got.Entries != 0 {
		t.Fatalf("tight store leaked after close: %+v", got)
	}
}
