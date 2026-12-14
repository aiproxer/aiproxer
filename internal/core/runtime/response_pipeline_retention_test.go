package runtime

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestRememberClientEvent_TextDeltasNotRetained pins the #3049 retention bound:
// released text deltas are counted and accumulated as customer text, but the
// per-event history must not grow with the number of text deltas.
func TestRememberClientEvent_TextDeltasNotRetained(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	const deltas = 1500
	for range deltas {
		p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	}
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "r"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: "{}"})

	if got := len(p.seenEventsCopy()); got != 1 {
		t.Fatalf("retained evidence events = %d, want 1 tool-args marker independent of text delta count", got)
	}
	var wire accumulatorSnapWire
	if err := jsoncodec.Unmarshal(p.accumulatorSnapshot().Bytes(), &wire); err != nil {
		t.Fatalf("decode accumulator snapshot: %v", err)
	}
	if wire.Events != deltas+2 {
		t.Fatalf("accumulator event count = %d, want %d released events", wire.Events, deltas+2)
	}
	if text := p.releasedOutputText(); text != strings.Repeat("x", deltas) {
		t.Fatalf("released text length = %d, want one concatenated copy of %d deltas", len(text), deltas)
	}
	content := p.contentEvents()
	if len(content) != 3 {
		t.Fatalf("customer content events = %d, want text/reasoning/tool-args runs", len(content))
	}
}

// TestRememberClientEvent_ToolArgsMarkersCoalesce pins that consecutive
// same-call args deltas retain one marker event, while a different call or a
// different non-empty tool name retains its own marker in order.
func TestRememberClientEvent_ToolArgsMarkersCoalesce(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-1", ToolName: "get_weather"})
	for range 5 {
		p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: `{"ci`})
	}
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "between"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: `ty":"NYC"}`})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-2", Delta: "{}"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-1"})

	seen := p.seenEventsCopy()
	want := []aipapi.EventKind{
		aipapi.EventToolCallStarted,
		aipapi.EventToolCallArgsDelta,
		aipapi.EventToolCallArgsDelta,
		aipapi.EventToolCallFinished,
	}
	if len(seen) != len(want) {
		t.Fatalf("retained events = %d (%v), want %d markers", len(seen), seen, len(want))
	}
	for i, kind := range want {
		if seen[i].Kind != kind {
			t.Fatalf("retained[%d].Kind = %q, want %q", i, seen[i].Kind, kind)
		}
	}
	wantArgs := strings.Repeat(`{"ci`, 5) + `ty":"NYC"}`
	if seen[1].ToolCallID != "call-1" || seen[1].Delta != wantArgs || seen[2].ToolCallID != "call-2" || seen[2].Delta != "{}" {
		t.Fatalf("args markers = %+v / %+v, want call-1 with concatenated fragments %q then call-2 {}", seen[1], seen[2], wantArgs)
	}
}

// TestRememberClientEvent_ConflictingThenEmptyArgsBreaksRun is the MEDIUM-1
// regression: a fragment whose non-empty tool name conflicts with the trusted
// index name fails pending-collector resolution for that fragment, while a
// following empty-name fragment for the same call resolves through the trusted
// index and upserts its fact (the parent per-fragment replay). The empty-name
// fragment must therefore break the coalesced run instead of being absorbed
// into the conflicting-name marker, or the fact is lost.
func TestRememberClientEvent_ConflictingThenEmptyArgsBreaksRun(t *testing.T) {
	t.Parallel()

	// The trusted name comes only from the baseline index, so no retained
	// Started event can upsert the fact and mask a lost empty-name replay.
	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "bogus", Delta: `{`})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: `}`})

	seen := p.seenEventsCopy()
	if len(seen) != 2 {
		t.Errorf("retained events = %d (%v), want conflicting-name and empty-name markers as separate runs", len(seen), seen)
	} else if seen[0].ToolName != "bogus" || seen[0].Delta != `{` || seen[1].ToolName != "" || seen[1].Delta != `}` {
		t.Errorf("args markers = %+v / %+v, want bogus %q then empty-name %q", seen[0], seen[1], `{`, `}`)
	}

	facts := recvTurnFacts{baselineToolNames: map[string]string{"c1": "trusted"}}
	actions, supplementSafe, boundarySafe := p.pendingOrdinaryActions(facts, nil, nil)
	if len(actions) != 1 || actions[0].CallID != "c1" || actions[0].Name != "trusted" ||
		actions[0].Kind != aipapi.ItemKindToolCall || actions[0].Status != aipapi.ItemStatusInProgress {
		t.Fatalf("pending actions = %+v, want one trusted InProgress fact upserted by the empty-name fragment", actions)
	}
	if supplementSafe || boundarySafe {
		t.Fatalf("supplementSafe=%v boundarySafe=%v, want both false after the conflicting-name fragment", supplementSafe, boundarySafe)
	}

	// The reviewer-literal shape: a retained trusted Started, then the same
	// conflicting-then-empty fragments. Markers still split per fragment name.
	started := newResponsePipeline()
	started.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: "trusted"})
	started.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "bogus", Delta: `{`})
	started.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: `}`})
	seen = started.seenEventsCopy()
	if len(seen) != 3 || seen[1].ToolName != "bogus" || seen[1].Delta != `{` || seen[2].ToolName != "" || seen[2].Delta != `}` {
		t.Fatalf("retained events = %+v, want Started plus bogus and empty-name markers with their own bytes", seen)
	}
	actions, supplementSafe, boundarySafe = started.pendingOrdinaryActions(recvTurnFacts{}, nil, nil)
	if len(actions) != 1 || actions[0].CallID != "c1" || actions[0].Name != "trusted" || boundarySafe {
		t.Fatalf("pending actions = %+v supplementSafe=%v boundarySafe=%v, want trusted fact with boundarySafe=false", actions, supplementSafe, boundarySafe)
	}
}

// TestOmitMeaningfulContent_DroppedFacts pins the compact omit-terminal facts:
// whitespace-only text never counts as meaningful, non-whitespace text and
// other OutputCommitted kinds count even though their events are not retained.
func TestOmitMeaningfulContent_DroppedFacts(t *testing.T) {
	t.Parallel()

	blank := newResponsePipeline()
	blank.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "  \n\t "})
	blank.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "thinking"})
	blank.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: "{}"})
	if blank.omitMeaningfulContent() {
		t.Fatal("whitespace text, reasoning, and tool args must not count as meaningful omitted-finish content")
	}

	meaningful := newResponsePipeline()
	meaningful.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "answer"})
	if !meaningful.omitMeaningfulContent() {
		t.Fatal("non-whitespace dropped text delta must count as meaningful omitted-finish content")
	}

	other := newResponsePipeline()
	other.rememberClientEvent(aipapi.Event{Kind: aipapi.EventDecisionResult})
	if !other.omitMeaningfulContent() {
		t.Fatal("dropped OutputCommitted default-kind event must count as meaningful omitted-finish content")
	}
}

// TestRememberClientEvent_EmptyThenNamedArgsBreaksRun pins the other direction
// of exact-name absorb: a run opened by an empty-name fragment does not absorb
// a later named fragment for the same call, so the pending collector replays
// the empty fragment's trusted-index resolution and the named fragment's own
// resolution as separate markers.
func TestRememberClientEvent_EmptyThenNamedArgsBreaksRun(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "a"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "bogus", Delta: "b"})

	seen := p.seenEventsCopy()
	if len(seen) != 2 || seen[0].ToolName != "" || seen[0].Delta != "a" || seen[1].ToolName != "bogus" || seen[1].Delta != "b" {
		t.Fatalf("args markers = %+v, want empty-name %q then bogus %q as separate runs", seen, "a", "b")
	}
	facts := recvTurnFacts{baselineToolNames: map[string]string{"c1": "trusted"}}
	actions, supplementSafe, boundarySafe := p.pendingOrdinaryActions(facts, nil, nil)
	if len(actions) != 1 || actions[0].CallID != "c1" || actions[0].Name != "trusted" || supplementSafe || boundarySafe {
		t.Fatalf("pending actions = %+v supplementSafe=%v boundarySafe=%v, want trusted fact from the empty-name fragment with both safeties false", actions, supplementSafe, boundarySafe)
	}

	// Empty then the trusted name itself also breaks the run; both fragments
	// resolve to the same trusted fact, so the boundary stays supplement-safe
	// (unresolved only because the call never finished).
	trustedNamed := newResponsePipeline()
	trustedNamed.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "a"})
	trustedNamed.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "trusted", Delta: "b"})
	if seen = trustedNamed.seenEventsCopy(); len(seen) != 2 || seen[0].ToolName != "" || seen[1].ToolName != "trusted" {
		t.Fatalf("args markers = %+v, want empty-name then trusted-name markers as separate runs", seen)
	}
	actions, supplementSafe, boundarySafe = trustedNamed.pendingOrdinaryActions(facts, nil, nil)
	if len(actions) != 1 || actions[0].Name != "trusted" || !supplementSafe || boundarySafe {
		t.Fatalf("pending actions = %+v supplementSafe=%v boundarySafe=%v, want trusted fact, supplementSafe=true, boundarySafe=false (unfinished)", actions, supplementSafe, boundarySafe)
	}
}

// TestRememberClientEvent_ToolArgsInterleavedCalls pins that alternating calls
// each break the open run: markers stay per-segment in released order and the
// fragment bytes partition exactly across them.
func TestRememberClientEvent_ToolArgsInterleavedCalls(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	for _, frag := range []struct{ call, delta string }{
		{"call-a", "a1"}, {"call-b", "b1"}, {"call-a", "a2"}, {"call-b", "b2"},
	} {
		p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: frag.call, Delta: frag.delta})
	}

	seen := p.seenEventsCopy()
	wantCalls := []string{"call-a", "call-b", "call-a", "call-b"}
	wantDeltas := []string{"a1", "b1", "a2", "b2"}
	if len(seen) != len(wantCalls) {
		t.Fatalf("retained events = %d (%+v), want one marker per interleaved segment", len(seen), seen)
	}
	for i := range seen {
		if seen[i].ToolCallID != wantCalls[i] || seen[i].Delta != wantDeltas[i] {
			t.Fatalf("marker[%d] = %s %q, want %s %q", i, seen[i].ToolCallID, seen[i].Delta, wantCalls[i], wantDeltas[i])
		}
	}
}

// TestRememberClientEvent_ToolArgsSnapshotMidRun pins that a snapshot taken
// mid-run finalizes and splits the run: the handed-out copy keeps its bytes,
// later fragments form a second marker, and the markers partition the
// fragment total with no duplication or loss.
func TestRememberClientEvent_ToolArgsSnapshotMidRun(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "a"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "b"})
	mid := p.seenEventsCopy()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "c"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "d"})

	if len(mid) != 1 || mid[0].Delta != "ab" {
		t.Fatalf("mid-run snapshot = %+v, want one marker carrying %q", mid, "ab")
	}
	seen := p.seenEventsCopy()
	if len(seen) != 2 || seen[0].Delta != "ab" || seen[1].Delta != "cd" {
		t.Fatalf("args markers = %+v, want %q and %q partitioning the fragment total", seen, "ab", "cd")
	}
	if mid[0].Delta != "ab" {
		t.Fatalf("mid-run snapshot mutated after later fragments: %q, want %q", mid[0].Delta, "ab")
	}
	var wire accumulatorSnapWire
	if err := jsoncodec.Unmarshal(p.accumulatorSnapshot().Bytes(), &wire); err != nil {
		t.Fatalf("decode accumulator snapshot: %v", err)
	}
	if wire.Events != 4 {
		t.Fatalf("accumulator event count = %d, want 4 released args fragments", wire.Events)
	}
}

// TestContentEvents_TextReasoningTextAlternation pins the customer run
// partition order when kinds alternate back: only consecutive same-kind
// deltas merge, and each builder slice stays exact.
func TestContentEvents_TextReasoningTextAlternation(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "a"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "r1"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "b"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "c"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "r2"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "d"})

	content := p.contentEvents()
	want := []struct {
		kind  aipapi.EventKind
		delta string
	}{
		{aipapi.EventTextDelta, "a"},
		{aipapi.EventReasoningDelta, "r1"},
		{aipapi.EventTextDelta, "bc"},
		{aipapi.EventReasoningDelta, "r2"},
		{aipapi.EventTextDelta, "d"},
	}
	if len(content) != len(want) {
		t.Fatalf("customer content events = %d (%+v), want %d runs", len(content), content, len(want))
	}
	for i, run := range want {
		if content[i].Kind != run.kind || content[i].Delta != run.delta {
			t.Fatalf("content[%d] = %q %q, want %q %q", i, content[i].Kind, content[i].Delta, run.kind, run.delta)
		}
	}
	if text := p.releasedOutputText(); text != "abcd" {
		t.Fatalf("released text = %q, want %q", text, "abcd")
	}
}

// TestRememberClientEvent_ZeroLengthDeltas pins zero-length handling: they
// create no customer content run, a zero-length args fragment still retains
// its (empty) marker for the pending collector, and every source retains
// the exact released-event count.
func TestRememberClientEvent_ZeroLengthDeltas(t *testing.T) {
	t.Parallel()

	p := newResponsePipeline()
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1"})

	seen := p.seenEventsCopy()
	if len(seen) != 1 || seen[0].Kind != aipapi.EventToolCallArgsDelta || seen[0].ToolCallID != "c1" || seen[0].Delta != "" {
		t.Fatalf("retained events = %+v, want one empty-bytes args marker", seen)
	}
	content := p.contentEvents()
	if len(content) != 1 || content[0].Kind != aipapi.EventTextDelta || content[0].Delta != "x" {
		t.Fatalf("customer content events = %+v, want only the non-empty text run", content)
	}
	var wire accumulatorSnapWire
	if err := jsoncodec.Unmarshal(p.accumulatorSnapshot().Bytes(), &wire); err != nil {
		t.Fatalf("decode accumulator snapshot: %v", err)
	}
	if wire.Events != 6 {
		t.Fatalf("accumulator event count = %d, want 6 released events including zero-length deltas", wire.Events)
	}
	if text := p.releasedOutputText(); text != "x" {
		t.Fatalf("released text = %q, want %q", text, "x")
	}
}
