package diag_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// orderedLeafSpy is a counting OrderedLeafLookup backed by collected items.
type orderedLeafSpy struct {
	items   []diag.DerivedOrderedLeafItem
	hits    atomic.Int64
	misses  atomic.Int64
	corrupt bool
}

func (s *orderedLeafSpy) OrderedLeaf(_ context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	if index >= 0 && index < len(s.items) {
		it := s.items[index]
		if it.HasLeaf && bytes.Equal(frame, it.Frame) {
			s.hits.Add(1)
			sum := it.Sum
			if s.corrupt && index == 0 {
				sum[0] ^= 0xff
			}
			return it.Length, sum, true
		}
	}
	s.misses.Add(1)
	return 0, [32]byte{}, false
}

type orderedLeafBlobSource struct {
	text string
}

func (s *orderedLeafBlobSource) Len() int64       { return int64(len(s.text)) }
func (s *orderedLeafBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *orderedLeafBlobSource) Open() (io.ReadCloser, error) {
	return &orderedLeafBlobReader{src: s, r: strings.NewReader(s.text)}, nil
}

type orderedLeafBlobReader struct {
	src *orderedLeafBlobSource
	r   io.Reader
}

func (r *orderedLeafBlobReader) Read(p []byte) (int, error) { return r.r.Read(p) }
func (r *orderedLeafBlobReader) Close() error               { return nil }

func (r *orderedLeafBlobReader) VerifiedDigestProof() (any, error) {
	return blobread.VerifiedDigestProof(r, r.src.Len(), sha256.Sum256([]byte(r.src.text))), nil
}

func (r *orderedLeafBlobReader) IsBackingReader(reader io.ReadCloser) bool { return reader == r }

func orderedLeafBlob(t *testing.T, text string) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(&orderedLeafBlobSource{text: text})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func orderedLeafItems(t *testing.T) []aipapi.Item {
	t.Helper()
	return []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "inline ordered text"},
			{Kind: aipapi.ContentPartText, TextBlob: orderedLeafBlob(t, "spilled ordered text")},
			{Kind: aipapi.ContentPartJSON, Text: "json kind text"},
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartRefusal, Refusal: "refusal body"},
			{Kind: aipapi.ContentPartFileRef, FileRef: "file-1", FileData: "file body"},
		}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "call_1", Name: "tool", Output: "plain output", CustomOutput: json.RawMessage(`["structured"]`),
		}},
	}
}

func orderedCollect(t *testing.T, items []aipapi.Item, prev string) ([32]byte, []diag.DerivedOrderedLeafItem) {
	t.Helper()
	memo := diag.NewOrderedLeafMemo(t.Context(), nil, true)
	sum, ok := diag.OrderedMeteringSumWithMemo(items, prev, memo)
	if !ok {
		t.Fatal("ordered metering sum failed")
	}
	return sum, memo.DerivedItems()
}

func TestOrderedLeafMemo_SecondTurnHitsAndParity(t *testing.T) {
	t.Parallel()
	items := orderedLeafItems(t)
	cold, ok := diag.OrderedMeteringSum(items, "")
	if !ok {
		t.Fatal("cold ordered sum failed")
	}
	collectedSum, collected := orderedCollect(t, items, "")
	if collectedSum != cold {
		t.Fatalf("collecting sum differs from cold")
	}
	// Text leaves: inline text, spilled text, JSON-kind contentpart text,
	// refusal, file data, and plain tool output = 6. Custom output is a raw
	// carrier, not a text leaf.
	if len(collected) != 6 {
		t.Fatalf("collected leaves=%d, want 6: %+v", len(collected), collected)
	}

	spy := &orderedLeafSpy{items: collected}
	memo := diag.NewOrderedLeafMemo(t.Context(), spy, false)
	got, ok := diag.OrderedMeteringSumWithMemo(items, "", memo)
	if !ok {
		t.Fatal("memo ordered sum failed")
	}
	if got != cold {
		t.Fatalf("memo sum differs from cold")
	}
	if spy.hits.Load() != 6 || spy.misses.Load() != 0 {
		t.Fatalf("hits=%d misses=%d, want 6/0", spy.hits.Load(), spy.misses.Load())
	}

	corruptSpy := &orderedLeafSpy{items: collected, corrupt: true}
	corruptMemo := diag.NewOrderedLeafMemo(t.Context(), corruptSpy, false)
	bad, ok := diag.OrderedMeteringSumWithMemo(items, "", corruptMemo)
	if !ok {
		t.Fatal("corrupt ordered sum failed")
	}
	if bad == cold {
		t.Fatal("corrupted staged leaf did not affect the ordered sum; memo value unused")
	}
}

func TestOrderedLeafMemo_MutationsParity(t *testing.T) {
	t.Parallel()
	items := orderedLeafItems(t)
	_, collected := orderedCollect(t, items, "")

	mutated := orderedLeafItems(t)
	mutated[0].Content[0].Text = "inline ordered TEXT"

	spilledMutated := orderedLeafItems(t)
	spilledMutated[0].Content[1].TextBlob = orderedLeafBlob(t, "spilled ordered TEXT")

	appended := append(orderedLeafItems(t), aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: "new tail"},
	}})

	reordered := orderedLeafItems(t)
	reordered[0], reordered[1] = reordered[1], reordered[0]

	fieldChanged := orderedLeafItems(t)
	fieldChanged[1].Content[0].Refusal = "refusal BODY"

	for _, tc := range []struct {
		name string
		leaf []aipapi.Item
		prev string
	}{
		{name: "inline mutation", leaf: mutated},
		{name: "spilled mutation", leaf: spilledMutated},
		{name: "appended item", leaf: appended},
		{name: "reordered items", leaf: reordered},
		{name: "refusal field mutation", leaf: fieldChanged},
		{name: "previous response changed", leaf: items, prev: "resp_parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cold, ok := diag.OrderedMeteringSum(tc.leaf, tc.prev)
			if !ok {
				t.Fatal("cold ordered sum failed")
			}
			spy := &orderedLeafSpy{items: collected}
			memo := diag.NewOrderedLeafMemo(t.Context(), spy, false)
			got, ok := diag.OrderedMeteringSumWithMemo(tc.leaf, tc.prev, memo)
			if !ok {
				t.Fatal("memo ordered sum failed")
			}
			if got != cold {
				t.Fatalf("memo sum %x != cold %x", got, cold)
			}
		})
	}
}

// orderedLeafStore is a minimal real prefixreuse store proving one fixed scope.
type orderedLeafStore struct {
	s        *prefixreuse.Store
	scope    prefixreuse.Scope
	deadline time.Time
}

func newOrderedLeafStore(t *testing.T) *orderedLeafStore {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	f := &orderedLeafStore{scope: prefixreuse.Scope{Key: "owner/session/route", ALegID: "leg"}, deadline: time.Now().Add(time.Hour)}
	probe := func(_ context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
		return prefixreuse.ScopeProof{Request: in.Request, Generation: 1, Scope: f.scope, Deadline: f.deadline}, true
	}
	confirm := func(_ context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
		return prefixreuse.TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, true
	}
	alive := func(context.Context, prefixreuse.Scope) bool { return true }
	f.s, err = prefixreuse.NewStore(budget, prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute}, probe, confirm, alive)
	if err != nil {
		t.Fatal(err)
	}
	if !f.s.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	t.Cleanup(f.s.Close)
	return f
}

func orderedLeafRequestID(n uint64) prefixreuse.RequestID {
	var id prefixreuse.RequestID
	binary.LittleEndian.PutUint64(id[:], n)
	return id
}

func (f *orderedLeafStore) stageAndPublish(t *testing.T, req uint64, items []diag.DerivedOrderedLeafItem) {
	t.Helper()
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = diag.OrderedLeafMemoFormat
		stored[i].Exact = item.Frame
		if item.HasLeaf {
			stored[i].Values = prefixreuse.ItemValues{
				Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true,
			}
		}
	}
	cand, ok := f.s.StageDerived(t.Context(), prefixreuse.ProbeInput{Request: orderedLeafRequestID(req)}, stored)
	if !ok {
		t.Fatal("derived staging refused")
	}
	t.Cleanup(cand.Discard)
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("derived publication refused")
	}
}

type orderedLeafAdapter struct {
	memo *prefixreuse.RequestMemo
	hits atomic.Int64
}

func (a *orderedLeafAdapter) OrderedLeaf(ctx context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	vals, ok := a.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: diag.OrderedLeafMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasLeaf {
		return 0, [32]byte{}, false
	}
	a.hits.Add(1)
	return vals.Leaf.Length, vals.Leaf.Sum, true
}

func (f *orderedLeafStore) memo(t *testing.T, req uint64) *prefixreuse.RequestMemo {
	t.Helper()
	lease, ok := f.s.Acquire(t.Context(), prefixreuse.ProbeInput{Request: orderedLeafRequestID(req)})
	if !ok {
		t.Fatal("lease refused")
	}
	t.Cleanup(lease.Release)
	memo, ok := lease.RequestMemo(t.Context(), prefixreuse.ProbeInput{Request: orderedLeafRequestID(req)})
	if !ok {
		t.Fatal("memo refused")
	}
	t.Cleanup(memo.Close)
	return memo
}

func TestOrderedLeafMemo_RealStoreStagePublishHit(t *testing.T) {
	t.Parallel()
	f := newOrderedLeafStore(t)
	items := orderedLeafItems(t)
	cold, collected := orderedCollect(t, items, "")
	f.stageAndPublish(t, 1, collected)

	adapter := &orderedLeafAdapter{memo: f.memo(t, 2)}
	memo := diag.NewOrderedLeafMemo(t.Context(), adapter, false)
	got, ok := diag.OrderedMeteringSumWithMemo(items, "", memo)
	if !ok {
		t.Fatal("memo ordered sum failed")
	}
	if got != cold {
		t.Fatalf("real-store memo sum differs from cold")
	}
	if adapter.hits.Load() != int64(len(collected)) {
		t.Fatalf("adapter hits=%d, want %d", adapter.hits.Load(), len(collected))
	}
}

func FuzzOrderedLeafMemoParity(f *testing.F) {
	for _, seed := range []string{"", "a", "hello ordered world", "x\x00y", "resp_123"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512 {
			t.Skip()
		}
		text := string(data)
		items := []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: text},
				{Kind: aipapi.ContentPartRefusal, Refusal: text},
			}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{Output: text}},
		}
		cold, ok := diag.OrderedMeteringSum(items, "")
		if !ok {
			t.Fatal("cold ordered sum failed")
		}
		_, collected := orderedCollect(t, items, "")
		spy := &orderedLeafSpy{items: collected}
		got, ok := diag.OrderedMeteringSumWithMemo(items, "", diag.NewOrderedLeafMemo(t.Context(), spy, false))
		if !ok {
			t.Fatal("memo ordered sum failed")
		}
		if got != cold {
			t.Fatalf("memo=%x cold=%x data=%q", got, cold, data)
		}
		if spy.hits.Load() != int64(len(collected)) {
			t.Fatalf("hits=%d want %d data=%q", spy.hits.Load(), len(collected), data)
		}
	})
}
