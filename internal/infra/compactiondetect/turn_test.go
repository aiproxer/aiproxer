package compactiondetect

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
)

// turnScope mirrors the optional internal admission capability the runtime
// consumes structurally. compactiondetect must not import internal/core, so the
// view crosses the package boundary as an opaque value that implements the
// runtime detector port.
type turnScope interface {
	ForTurn(aLegID string, active bool) any
}

// detectionPort mirrors runtime.CompactionDetector without importing core.
type detectionPort interface {
	PreviewRequest(compaction.PreservationMeta, aipapi.Call) compaction.RequestPreview
	RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event
	PreviewResponse(compaction.PreservationMeta, aipapi.Event) compaction.ResponsePreview
	ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event
}

func turnAdmission(t *testing.T, d *Detector, aLegID string, active bool) detectionPort {
	t.Helper()
	scoped, ok := any(d).(turnScope)
	if !ok {
		t.Fatalf("%T must implement the optional ForTurn admission method", d)
	}
	raw := scoped.ForTurn(aLegID, active)
	if !active {
		if raw != nil {
			t.Fatalf("inactive turn must yield no detector view, got %T", raw)
		}
		return nil
	}
	port, ok := raw.(detectionPort)
	if !ok {
		t.Fatalf("active turn view %T must implement the detector port", raw)
	}
	return port
}

func turnMeta(aLegID, traceID string) compaction.PreservationMeta {
	return compaction.PreservationMeta{TraceID: traceID, ALegID: aLegID, BLegID: "b-leg-1", AttemptSeq: 1, SessionID: "sess-1"}
}

// currentEpoch returns the epoch the detector currently attaches to aLegID, or
// nil when none is attached. Tests assert epoch identity, not just event
// absence: a reused epoch can also stay silent for a single request.
func currentEpoch(d *Detector, aLegID string) *legState {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.legs[aLegID]
}

// TestForTurn_inactiveStartsFreshObservationEpoch proves a per-request policy
// gap does not let the first re-enabled turn compare against pre-gap history:
// the inactive turn clears only the admission epoch reference, and the next
// active turn installs a fresh baseline without emitting a heuristic.
func TestForTurn_inactiveStartsFreshObservationEpoch(t *testing.T) {
	t.Parallel()
	d := testDetector(t)
	const leg = "leg-gap"

	enabled := turnAdmission(t, d, leg, true)
	if evs := enabled.RequestOpened(turnMeta(leg, "tr-gap-1"), itemCall(bigText(40000), "tail-one", "tail-two")); len(evs) != 0 {
		t.Fatalf("baseline request emitted: %+v", evs)
	}

	turnAdmission(t, d, leg, false)

	resumed := turnAdmission(t, d, leg, true)
	rewritten := itemCall(bigText(6000), "tail-one", "tail-two")
	if evs := resumed.RequestOpened(turnMeta(leg, "tr-gap-2"), rewritten); len(evs) != 0 {
		t.Fatalf("first active turn after a gap must not infer compaction from stale history: %+v", evs)
	}
}

// TestForTurn_newEpochRecordsBaseline proves the epoch started after a gap is a
// real baseline, so the following enabled turn is detected normally. Identity
// is asserted, not just silence: a reused epoch re-baselines on the next
// request and would emit nothing either, so event absence alone proves nothing.
func TestForTurn_newEpochRecordsBaseline(t *testing.T) {
	t.Parallel()
	d := testDetector(t)
	const leg = "leg-resume"

	enabled := turnAdmission(t, d, leg, true)
	enabled.RequestOpened(turnMeta(leg, "tr-resume-1"), itemCall(bigText(40000), "tail-one", "tail-two"))
	preGap := currentEpoch(d, leg)
	if preGap == nil {
		t.Fatal("baseline turn did not attach an epoch")
	}

	turnAdmission(t, d, leg, false)
	if got := currentEpoch(d, leg); got != nil {
		t.Fatalf("policy gap left the pre-gap epoch attached (%p), want none", got)
	}

	resumed := turnAdmission(t, d, leg, true)
	if got := currentEpoch(d, leg); got == nil || got == preGap {
		t.Fatalf("re-enabled turn reused the pre-gap epoch (%p), want a fresh one", got)
	}
	if evs := resumed.RequestOpened(turnMeta(leg, "tr-resume-2"), itemCall(bigText(40000), "tail-one", "tail-two")); len(evs) != 0 {
		t.Fatalf("new epoch baseline emitted: %+v", evs)
	}
	evs := resumed.RequestOpened(turnMeta(leg, "tr-resume-3"), itemCall(bigText(6000), "tail-one", "tail-two"))
	if len(evs) != 1 || evs[0].Evidence != compaction.EvidenceHistoryHeuristic {
		t.Fatalf("new epoch did not keep detecting: %+v", evs)
	}
}

// TestForTurn_activeTurnsShareObservationEpoch proves an uninterrupted enabled
// sequence keeps the existing per-A-leg history and heuristic behavior.
func TestForTurn_activeTurnsShareObservationEpoch(t *testing.T) {
	t.Parallel()
	d := testDetector(t)
	const leg = "leg-continuous"

	first := turnAdmission(t, d, leg, true)
	if evs := first.RequestOpened(turnMeta(leg, "tr-cont-1"), itemCall(bigText(40000), "tail-one", "tail-two")); len(evs) != 0 {
		t.Fatalf("baseline request emitted: %+v", evs)
	}
	baselineEpoch := currentEpoch(d, leg)

	second := turnAdmission(t, d, leg, true)
	if got := currentEpoch(d, leg); got == nil || got != baselineEpoch {
		t.Fatalf("uninterrupted enabled turns replaced the epoch (%p -> %p), want shared history", baselineEpoch, got)
	}
	evs := second.RequestOpened(turnMeta(leg, "tr-cont-2"), itemCall(bigText(6000), "tail-one", "tail-two"))
	if len(evs) != 1 || evs[0].Evidence != compaction.EvidenceHistoryHeuristic {
		t.Fatalf("continuous enabled turns lost history: %+v", evs)
	}
}

// TestForTurn_pinnedEpochRetainedAcrossGap proves an in-flight enabled turn
// keeps the epoch it was admitted into: a later gap and a new active epoch
// never clear the pinned turn's transaction, so its completion still emits.
func TestForTurn_pinnedEpochRetainedAcrossGap(t *testing.T) {
	t.Parallel()
	d := testDetector(t)
	const leg = "leg-pinned"

	pinned := turnAdmission(t, d, leg, true)
	start := textCall("ordinary user text", 0)
	start.Invocation.Operation = aipapi.OperationContextCompaction
	start.Invocation.DeliveryMode = aipapi.DeliveryModeNonStreaming
	if evs := pinned.RequestOpened(turnMeta(leg, "tr-pin-old"), start); len(evs) != 1 || evs[0].Phase != compaction.PhaseStarted {
		t.Fatalf("strict start missing on the pinned epoch: %+v", evs)
	}

	turnAdmission(t, d, leg, false)
	next := turnAdmission(t, d, leg, true)
	if evs := next.RequestOpened(turnMeta(leg, "tr-pin-new"), itemCall(bigText(40000), "fresh-baseline")); len(evs) != 0 {
		t.Fatalf("new epoch request emitted: %+v", evs)
	}

	completed := pinned.ResponseReleased(turnMeta(leg, "tr-pin-old"), aipapi.Event{
		Kind: aipapi.EventItem,
		Item: &aipapi.Item{Kind: aipapi.ItemKindCompaction, Status: aipapi.ItemStatusCompleted},
	})
	if len(completed) != 1 || completed[0].Phase != compaction.PhaseCompleted || completed[0].TraceID != "tr-pin-old" {
		t.Fatalf("pinned epoch completion was lost: %+v", completed)
	}
}

// TestForTurn_inactiveZeroAllocations proves the inactive admission path costs
// a bounded map lookup/delete and no allocation, even when an epoch exists.
func TestForTurn_inactiveZeroAllocations(t *testing.T) {
	d := testDetector(t)
	const leg = "leg-alloc"
	active := turnAdmission(t, d, leg, true)
	active.RequestOpened(turnMeta(leg, "tr-alloc-1"), itemCall(bigText(4096), "tail"))

	scoped, ok := any(d).(turnScope)
	if !ok {
		t.Fatalf("%T must implement the optional ForTurn admission method", d)
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = scoped.ForTurn(leg, false)
	})
	if allocs != 0 {
		t.Fatalf("inactive turn admission allocated %v times, want 0", allocs)
	}
}

// TestForTurn_blankAndNilReceivers proves the admission seam is total.
func TestForTurn_blankAndNilReceivers(t *testing.T) {
	t.Parallel()
	d := testDetector(t)
	scoped, ok := any(d).(turnScope)
	if !ok {
		t.Fatalf("%T must implement the optional ForTurn admission method", d)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if raw := scoped.ForTurn(blank, true); raw != nil {
			t.Fatalf("blank A-leg %q must not create a view, got %T", blank, raw)
		}
		if raw := scoped.ForTurn(blank, false); raw != nil {
			t.Fatalf("blank A-leg %q inactive view=%T", blank, raw)
		}
	}

	var nilDetector *Detector
	nilScoped, ok := any(nilDetector).(turnScope)
	if !ok {
		t.Fatal("typed nil *Detector must still expose the structural method")
	}
	if raw := nilScoped.ForTurn("leg", true); raw != nil {
		t.Fatalf("nil receiver yielded %T", raw)
	}
	if raw := nilScoped.ForTurn("leg", false); raw != nil {
		t.Fatalf("nil receiver inactive view=%T", raw)
	}
}

// BenchmarkForTurnInactive reports the bounded bookkeeping paid by a disabled
// turn: no request facts, no content scan, and no allocation.
func BenchmarkForTurnInactive(b *testing.B) {
	d := New(Config{})
	scoped, ok := any(d).(turnScope)
	if !ok {
		b.Fatalf("%T must implement the optional ForTurn admission method", d)
	}
	b.Run("never-observed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if v := scoped.ForTurn("leg-cold", false); v != nil {
				b.Fatalf("inactive view=%T", v)
			}
		}
	})
	tracked := &legState{}
	b.Run("tracked", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			d.mu.Lock()
			d.legs["leg-warm"] = tracked
			d.mu.Unlock()
			if v := scoped.ForTurn("leg-warm", false); v != nil {
				b.Fatalf("inactive view=%T", v)
			}
		}
	})
}
