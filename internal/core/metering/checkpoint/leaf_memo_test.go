package checkpoint_test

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
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// leafSpyLookup is a counting BillableLeafLookup backed by collected items.
type leafSpyLookup struct {
	items   []checkpoint.DerivedBillableLeafItem
	hits    atomic.Int64
	misses  atomic.Int64
	corrupt bool
}

func (s *leafSpyLookup) BillableLeaf(_ context.Context, index int, frame []byte) (int64, [32]byte, bool) {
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

func leafRichLegacyCall() aipapi.Call {
	temp := 0.7
	return aipapi.Call{
		ID:           "req-leaf",
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system instructions")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{
				aipapi.TextPart("first user text"),
				{Kind: aipapi.PartJSON, Content: json.RawMessage(`{"a":1}`)},
			}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Text: "thinking text", Reasoning: &aipapi.ReasoningPart{
				Dialect: "openai", Text: "think", Signature: "sig", Opaque: json.RawMessage(`{"o":true}`),
			}}}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("last user text")}},
		},
		Tools:   []aipapi.ToolDef{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Options: aipapi.GenerationOptions{Temperature: &temp},
	}
}

func leafCollectFreeze(t *testing.T, call aipapi.Call) (checkpoint.BillableFreeze, []checkpoint.DerivedBillableLeafItem) {
	t.Helper()
	memo := checkpoint.NewBillableLeafMemo(t.Context(), nil, true)
	f, err := checkpoint.FreezeBillableWithMemo(call, memo)
	if err != nil {
		t.Fatal(err)
	}
	return f, memo.DerivedItems()
}

func TestBillableLeafMemo_SecondTurnHitsAndParity(t *testing.T) {
	t.Parallel()
	call := leafRichLegacyCall()
	cold, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	collectedFreeze, items := leafCollectFreeze(t, call)
	if collectedFreeze != cold {
		t.Fatalf("collecting freeze differs from cold: %+v vs %+v", collectedFreeze, cold)
	}
	// 1 instruction part + 3 message parts (2+1+1) = 5 parts, two leaves each.
	if len(items) != 10 {
		t.Fatalf("collected leaves=%d, want 10", len(items))
	}
	for i, it := range items {
		if !it.HasLeaf {
			t.Fatalf("leaf %d has no value", i)
		}
	}

	spy := &leafSpyLookup{items: items}
	memo := checkpoint.NewBillableLeafMemo(t.Context(), spy, false)
	got, err := checkpoint.FreezeBillableWithMemo(call, memo)
	if err != nil {
		t.Fatal(err)
	}
	if got != cold {
		t.Fatalf("memo freeze differs from cold: %+v vs %+v", got, cold)
	}
	if spy.hits.Load() != int64(len(items)) || spy.misses.Load() != 0 {
		t.Fatalf("hits=%d misses=%d, want %d hits 0 misses", spy.hits.Load(), spy.misses.Load(), len(items))
	}

	// A corrupted staged leaf must change the result, proving the leaf sum
	// was actually sourced from the memo rather than recomputed.
	corruptSpy := &leafSpyLookup{items: items, corrupt: true}
	corruptMemo := checkpoint.NewBillableLeafMemo(t.Context(), corruptSpy, false)
	bad, err := checkpoint.FreezeBillableWithMemo(call, corruptMemo)
	if err != nil {
		t.Fatal(err)
	}
	if bad.Fingerprint == cold.Fingerprint {
		t.Fatal("corrupted staged leaf did not affect the fingerprint; memo value unused")
	}
	// Widening arithmetic stays current-turn: the corrupted freeze still
	// rejects widening against the genuine call.
	if err := bad.AssertNotWidened(call); err == nil {
		t.Fatal("corrupted freeze accepted the genuine call as unwidened")
	}
}

func TestBillableLeafMemo_MutationsParity(t *testing.T) {
	t.Parallel()
	base := leafRichLegacyCall()
	_, items := leafCollectFreeze(t, base)

	mutatedText := aipapi.CloneCall(base)
	mutatedText.Messages[0].Parts[0].Text = "first user TEXT"

	noContent := aipapi.CloneCall(base)
	noContent.Messages[1].Parts[0].Reasoning = nil

	appended := aipapi.CloneCall(base)
	appended.Messages = append(appended.Messages, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("brand new turn")}})

	reordered := aipapi.CloneCall(base)
	reordered.Messages[0], reordered.Messages[2] = reordered.Messages[2], reordered.Messages[0]

	outerChanged := aipapi.CloneCall(base)
	temp := 0.9
	outerChanged.Options.Temperature = &temp
	outerChanged.Tools = []aipapi.ToolDef{{Name: "other_tool", Parameters: json.RawMessage(`{"type":"array"}`)}}
	outerChanged.ToolChoice = aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired}

	kindChanged := aipapi.CloneCall(base)
	kindChanged.Messages[0].Parts[0].Kind = aipapi.PartJSON

	boundChanged := aipapi.CloneCall(base)
	boundChanged.Options.MaxOutputTokens = new(1234)

	for _, tc := range []struct {
		name     string
		call     aipapi.Call
		wantHits int64
	}{
		{name: "same-length text mutation", call: mutatedText, wantHits: 9},
		{name: "reasoning removed", call: noContent, wantHits: 10},
		{name: "appended message", call: appended, wantHits: 10},
		{name: "reordered messages", call: reordered, wantHits: -1},
		{name: "outer tools/options changed", call: outerChanged, wantHits: 10},
		{name: "part kind changed", call: kindChanged, wantHits: 10},
		{name: "output bound changed", call: boundChanged, wantHits: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cold, err := checkpoint.FreezeBillable(tc.call)
			if err != nil {
				t.Fatal(err)
			}
			spy := &leafSpyLookup{items: items}
			memo := checkpoint.NewBillableLeafMemo(t.Context(), spy, false)
			got, err := checkpoint.FreezeBillableWithMemo(tc.call, memo)
			if err != nil {
				t.Fatal(err)
			}
			if got.Fingerprint != cold.Fingerprint {
				t.Fatalf("memo fingerprint %x != cold %x", got.Fingerprint, cold.Fingerprint)
			}
			if tc.wantHits >= 0 && spy.hits.Load() != tc.wantHits {
				t.Fatalf("hits=%d, want %d", spy.hits.Load(), tc.wantHits)
			}
		})
	}
}

// leafBlobSource is a counting blob source whose reader carries a verified
// digest proof when proof is set, mirroring spill storage.
type leafBlobSource struct {
	text      string
	proof     bool
	bytesRead atomic.Int64
}

func (s *leafBlobSource) Len() int64       { return int64(len(s.text)) }
func (s *leafBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *leafBlobSource) Open() (io.ReadCloser, error) {
	return &leafBlobReader{src: s, r: strings.NewReader(s.text)}, nil
}

type leafBlobReader struct {
	src *leafBlobSource
	r   io.Reader
}

func (r *leafBlobReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.src.bytesRead.Add(int64(n))
	return n, err
}

func (r *leafBlobReader) Close() error { return nil }

func (r *leafBlobReader) VerifiedDigestProof() (any, error) {
	if !r.src.proof {
		return nil, nil
	}
	return blobread.VerifiedDigestProof(r, r.src.Len(), sha256.Sum256([]byte(r.src.text))), nil
}

func (r *leafBlobReader) IsBackingReader(reader io.ReadCloser) bool { return reader == r }

func leafBlobCall(t *testing.T, src *leafBlobSource) aipapi.Call {
	t.Helper()
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{
		{Kind: aipapi.PartText, TextBlob: blob},
	}}}}
}

func TestBillableLeafMemo_BlobParityAndMutatedExtentMisses(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("spilled history ", 64)
	src1 := &leafBlobSource{text: text, proof: true}
	call1 := leafBlobCall(t, src1)
	cold1, items := leafCollectFreeze(t, call1)
	if len(items) != 2 {
		t.Fatalf("leaves=%d, want 2 (text + empty content)", len(items))
	}

	// Same extent, fresh source with verified proof: every leaf hits and no
	// blob bytes are read.
	src2 := &leafBlobSource{text: text, proof: true}
	spy := &leafSpyLookup{items: items}
	got, err := checkpoint.FreezeBillableWithMemo(leafBlobCall(t, src2),
		checkpoint.NewBillableLeafMemo(t.Context(), spy, false))
	if err != nil {
		t.Fatal(err)
	}
	if got != cold1 {
		t.Fatalf("blob memo freeze differs from cold")
	}
	if spy.hits.Load() != 2 {
		t.Fatalf("hits=%d, want 2", spy.hits.Load())
	}
	if src2.bytesRead.Load() != 0 {
		t.Fatalf("verified blob bytes read=%d on memo hit, want 0", src2.bytesRead.Load())
	}

	// Same declared length, different bytes: the text leaf must miss and the
	// result must equal the cold computation for the mutated extent.
	mutated := "X" + text[1:]
	src3 := &leafBlobSource{text: mutated, proof: true}
	call3 := leafBlobCall(t, src3)
	cold3, err := checkpoint.FreezeBillable(call3)
	if err != nil {
		t.Fatal(err)
	}
	spy3 := &leafSpyLookup{items: items}
	got3, err := checkpoint.FreezeBillableWithMemo(call3,
		checkpoint.NewBillableLeafMemo(t.Context(), spy3, false))
	if err != nil {
		t.Fatal(err)
	}
	if got3.Fingerprint != cold3.Fingerprint || got3.Fingerprint == cold1.Fingerprint {
		t.Fatalf("mutated blob memo fingerprint=%x cold=%x original=%x", got3.Fingerprint, cold3.Fingerprint, cold1.Fingerprint)
	}
	if spy3.hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1 (empty content leaf only)", spy3.hits.Load())
	}
}

// The skip-proof contracts: paths that never consume a comparison digest
// must never consult the memo, even when one is supplied.
func TestBillableLeafMemo_SkipProofPathsNeverConsult(t *testing.T) {
	t.Parallel()
	call := leafRichLegacyCall()
	spy := &leafSpyLookup{}
	memo := checkpoint.NewBillableLeafMemo(t.Context(), spy, false)

	// Pure validation computes no comparison digest.
	if err := checkpoint.ValidateBillableContent(call); err != nil {
		t.Fatal(err)
	}
	if spy.hits.Load()+spy.misses.Load() != 0 {
		t.Fatal("ValidateBillableContent consulted the leaf memo")
	}

	// Frontend ingress has no comparison consumer and retains no proof.
	snap, err := checkpoint.CaptureFrontendIngress(checkpoint.FrontendIngressInput{
		Call: call, CheckpointID: "cp-fe", StreamID: "stream-fe", Now: time.Unix(10, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("frontend snapshot retained a proof: %+v", snap.Billable)
	}

	// Unexposed backend ingress (SkipContentProof) validates shape/blobs but
	// must not consult the memo or retain a proof.
	snapBE, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
		Call: call, AttemptID: "attempt-1", BLegID: "bleg-1", CheckpointID: "cp-be",
		StreamID: "stream-be", SkipContentProof: true, BillableMemo: memo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapBE.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("unexposed backend snapshot retained a proof: %+v", snapBE.Billable)
	}
	if spy.hits.Load()+spy.misses.Load() != 0 {
		t.Fatalf("skip-proof backend capture consulted the memo: hits=%d misses=%d", spy.hits.Load(), spy.misses.Load())
	}

	// The exposed freeze path is the consuming boundary: it consults the
	// memo and retains the proof.
	snapBE2, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
		Call: call, AttemptID: "attempt-2", BLegID: "bleg-2", CheckpointID: "cp-be2",
		StreamID: "stream-be2", BillableMemo: memo,
	})
	if err != nil {
		t.Fatal(err)
	}
	cold, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	if snapBE2.Billable != cold {
		t.Fatalf("exposed backend proof differs from cold freeze")
	}
	if spy.hits.Load()+spy.misses.Load() == 0 {
		t.Fatal("exposed backend capture never consulted the memo")
	}
}

// leafMemoStore is a minimal real prefixreuse store proving one fixed scope.
type leafMemoStore struct {
	s        *prefixreuse.Store
	scope    prefixreuse.Scope
	deadline time.Time
}

func newLeafMemoStore(t *testing.T) *leafMemoStore {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	f := &leafMemoStore{scope: prefixreuse.Scope{Key: "owner/session/route", ALegID: "leg"}, deadline: time.Now().Add(time.Hour)}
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

func leafMemoRequestID(n uint64) prefixreuse.RequestID {
	var id prefixreuse.RequestID
	binary.LittleEndian.PutUint64(id[:], n)
	return id
}

func (f *leafMemoStore) stageAndPublish(t *testing.T, req uint64, items []checkpoint.DerivedBillableLeafItem) {
	t.Helper()
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = checkpoint.BillableLeafMemoFormat
		stored[i].Exact = item.Frame
		if item.HasLeaf {
			stored[i].Values = prefixreuse.ItemValues{
				Leaf: prefixreuse.LeafValue{Length: item.Length, Sum: item.Sum}, HasLeaf: true,
			}
		}
	}
	cand, ok := f.s.StageDerived(t.Context(), prefixreuse.ProbeInput{Request: leafMemoRequestID(req)}, stored)
	if !ok {
		t.Fatal("derived staging refused")
	}
	t.Cleanup(cand.Discard)
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("derived publication refused")
	}
}

// leafMemoAdapter binds a real RequestMemo to BillableLeafLookup.
type leafMemoAdapter struct {
	memo *prefixreuse.RequestMemo
	hits atomic.Int64
	miss atomic.Int64
}

func (a *leafMemoAdapter) BillableLeaf(ctx context.Context, index int, frame []byte) (int64, [32]byte, bool) {
	vals, ok := a.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: checkpoint.BillableLeafMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasLeaf {
		a.miss.Add(1)
		return 0, [32]byte{}, false
	}
	a.hits.Add(1)
	return vals.Leaf.Length, vals.Leaf.Sum, true
}

func (f *leafMemoStore) memo(t *testing.T, req uint64) *prefixreuse.RequestMemo {
	t.Helper()
	lease, ok := f.s.Acquire(t.Context(), prefixreuse.ProbeInput{Request: leafMemoRequestID(req)})
	if !ok {
		t.Fatal("lease refused")
	}
	t.Cleanup(lease.Release)
	memo, ok := lease.RequestMemo(t.Context(), prefixreuse.ProbeInput{Request: leafMemoRequestID(req)})
	if !ok {
		t.Fatal("memo refused")
	}
	t.Cleanup(memo.Close)
	return memo
}

func TestBillableLeafMemo_RealStoreStagePublishHit(t *testing.T) {
	t.Parallel()
	f := newLeafMemoStore(t)
	call := leafRichLegacyCall()
	cold, items := leafCollectFreeze(t, call)
	f.stageAndPublish(t, 1, items)

	adapter := &leafMemoAdapter{memo: f.memo(t, 2)}
	got, err := checkpoint.FreezeBillableWithMemo(call,
		checkpoint.NewBillableLeafMemo(t.Context(), adapter, false))
	if err != nil {
		t.Fatal(err)
	}
	if got != cold {
		t.Fatalf("real-store memo freeze differs from cold")
	}
	if adapter.hits.Load() != int64(len(items)) {
		t.Fatalf("adapter hits=%d, want %d", adapter.hits.Load(), len(items))
	}

	// Turn 3 with mutated content: exact frames miss, cold parity holds.
	mutated := aipapi.CloneCall(call)
	mutated.Messages[2].Parts[0].Text = "mutated last user text"
	coldMut, err := checkpoint.FreezeBillable(mutated)
	if err != nil {
		t.Fatal(err)
	}
	adapter3 := &leafMemoAdapter{memo: f.memo(t, 3)}
	got3, err := checkpoint.FreezeBillableWithMemo(mutated,
		checkpoint.NewBillableLeafMemo(t.Context(), adapter3, false))
	if err != nil {
		t.Fatal(err)
	}
	if got3.Fingerprint != coldMut.Fingerprint {
		t.Fatalf("mutated memo fingerprint differs from cold")
	}
	if adapter3.hits.Load() >= int64(len(items)) {
		t.Fatalf("mutated turn hit every leaf: hits=%d", adapter3.hits.Load())
	}
}

func TestBillableLeafMemo_OrderedRegionParity(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{ID: "req-ordered-leaf", Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered body"}},
	}}}
	cold, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	om := diag.NewOrderedLeafMemo(t.Context(), nil, true)
	bm := checkpoint.NewBillableLeafMemo(t.Context(), nil, true).WithOrderedMemo(om)
	got, err := checkpoint.FreezeBillableWithMemo(call, bm)
	if err != nil {
		t.Fatal(err)
	}
	if got.Fingerprint != cold.Fingerprint {
		t.Fatalf("ordered collect freeze differs from cold")
	}
	if len(om.DerivedItems()) == 0 {
		t.Fatal("ordered memo collected no leaves")
	}
}

func FuzzBillableLeafMemoParity(f *testing.F) {
	for _, seed := range []string{"", "a", "hello world", "x\x00y", "longer seed text with spaces"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512 {
			t.Skip()
		}
		text := string(data)
		call := aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(text)}}},
			Messages: []aipapi.Message{
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text), {Kind: aipapi.PartJSON, Content: json.RawMessage(data)}}},
			},
		}
		_, items := leafCollectFreeze(t, call)
		spy := &leafSpyLookup{items: items}
		got, err := checkpoint.FreezeBillableWithMemo(call, checkpoint.NewBillableLeafMemo(t.Context(), spy, false))
		if err != nil {
			t.Fatal(err)
		}
		cold, err := checkpoint.FreezeBillable(call)
		if err != nil {
			t.Fatal(err)
		}
		if got.Fingerprint != cold.Fingerprint {
			t.Fatalf("memo=%x cold=%x data=%q", got.Fingerprint, cold.Fingerprint, data)
		}
		if spy.hits.Load() != int64(len(items)) {
			t.Fatalf("hits=%d want %d data=%q", spy.hits.Load(), len(items), data)
		}
		// Mutated turn must still equal cold.
		mutant := aipapi.CloneCall(call)
		if len(text) > 0 {
			mutant.Messages[0].Parts[0].Text = text[:len(text)-1] + "Z"
		} else {
			mutant.Messages[0].Parts[0].Text = "Z"
		}
		gotMut, err := checkpoint.FreezeBillableWithMemo(mutant, checkpoint.NewBillableLeafMemo(t.Context(), spy, false))
		if err != nil {
			t.Fatal(err)
		}
		coldMut, err := checkpoint.FreezeBillable(mutant)
		if err != nil {
			t.Fatal(err)
		}
		if gotMut.Fingerprint != coldMut.Fingerprint {
			t.Fatalf("mutant memo=%x cold=%x data=%q", gotMut.Fingerprint, coldMut.Fingerprint, data)
		}
	})
}
