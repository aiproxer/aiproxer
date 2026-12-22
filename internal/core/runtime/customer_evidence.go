package runtime

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/core/metering/plane"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// customerEvidenceAccumulator records client-visible canonical content released
// after response hooks and completion-gate resolution, immediately before the
// frontend encoder (design D1/D8). It never observes provider UsageDelta scopes
// or provider money. Released text is the StreamUsage / CountOutput OutputText
// source; reasoning and tool-arg deltas are retained as non-usage events for the
// same counting seam (CountOutput may ignore them — preserve that behavior).
//
// Retention is one concatenated builder per content kind plus a run list
// (kind, offset, length) describing how the builders partition back into
// released content events. Consecutive same-kind deltas extend one run, so a
// text-only stream retains a single run regardless of delta count; the delta
// strings themselves are copied into the builders and never retained by
// reference.
type customerEvidenceAccumulator struct {
	mu        sync.Mutex
	text      strings.Builder
	reasoning strings.Builder
	toolArgs  strings.Builder
	runs      []releasedContentRun
	// textLen is the number of observed text bytes.
	textLen int
	events  int
	settled atomic.Bool
	// boundary is the byte length of text already attributed to prior
	// attempts of the logical response when the latest continuation was
	// published. Progress detection observes only the text released since
	// this boundary, so identical answers on successive attempts compare
	// equal instead of looking like fresh evidence. Delivery, accounting,
	// and history keep using the cumulative text.
	boundary int
}

func newCustomerEvidenceAccumulator() *customerEvidenceAccumulator {
	return &customerEvidenceAccumulator{}
}

// ObserveReleased records one post-hook/post-gate event about to be released to
// the client. Non-content kinds (usage, keepalive, warning, finish) are ignored.
func (a *customerEvidenceAccumulator) ObserveReleased(ev aipapi.Event) {
	if a == nil {
		return
	}
	var builder *strings.Builder
	switch ev.Kind {
	case aipapi.EventTextDelta:
		builder = &a.text
	case aipapi.EventReasoningDelta:
		builder = &a.reasoning
	case aipapi.EventToolCallArgsDelta:
		builder = &a.toolArgs
	default:
		return
	}
	a.mu.Lock()
	off := builder.Len()
	if off+len(ev.Delta) > builder.Cap() {
		// strings.Builder.Grow allocates 2*cap+n; plain appends of large chunks
		// grow by only ~1.25x and re-copy the payload per chunk. Growing by the
		// current length keeps total copying near-linear in the payload.
		builder.Grow(off + len(ev.Delta))
	}
	builder.WriteString(ev.Delta)
	if ev.Kind == aipapi.EventTextDelta {
		a.textLen += len(ev.Delta)
	}
	if len(ev.Delta) > 0 {
		if n := len(a.runs); n > 0 && a.runs[n-1].kind == ev.Kind && a.runs[n-1].off+a.runs[n-1].n == off {
			a.runs[n-1].n += len(ev.Delta)
		} else {
			a.runs = append(a.runs, releasedContentRun{kind: ev.Kind, off: off, n: len(ev.Delta)})
		}
	}
	a.events++
	a.mu.Unlock()
}

// releasedContentRun partitions one kind builder back into released content
// events: consecutive same-kind deltas share one run, so [customerEvidenceAccumulator.contentEvents]
// rebuilds coalesced events whose concatenated deltas per kind are byte-identical
// to the released stream. Zero-length deltas contribute no run.
type releasedContentRun struct {
	kind aipapi.EventKind
	off  int
	n    int
}

// Snapshot returns released text and content-event count for settlement.
func (a *customerEvidenceAccumulator) Snapshot() (text, reasoning, toolArgs string, events int) {
	if a == nil {
		return "", "", "", 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.text.String(), a.reasoning.String(), a.toolArgs.String(), a.events
}

// resetContent clears released buffers on B-leg replacement (mirrors visibleText.Reset).
// Builders are replaced rather than reset so strings already handed out by
// Snapshot keep their own backing array.
func (a *customerEvidenceAccumulator) resetContent() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.text = strings.Builder{}
	a.reasoning = strings.Builder{}
	a.toolArgs = strings.Builder{}
	a.runs = nil
	a.textLen = 0
	a.events = 0
	a.boundary = 0
	a.mu.Unlock()
}

// markAttemptBoundary snapshots the current text length as the start of the
// latest continuation's attempt. The newly published attempt has released
// nothing yet, so everything accumulated so far belongs to prior attempts.
// Every continuation re-snapshots. A nil accumulator is a no-op.
func (a *customerEvidenceAccumulator) markAttemptBoundary() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.boundary = a.textLen
	a.mu.Unlock()
}

// attemptText reports the text released since the latest attempt boundary, for
// progress detection only. The buffer is append-only between a boundary
// snapshot and the next reset, so the boundary is always a prefix of the
// current text; each appended delta is a complete string, so the cut is always
// on a character boundary. A boundary that is not a usable prefix falls back
// to the cumulative text.
func (a *customerEvidenceAccumulator) attemptText() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	full := a.text.String()
	if a.boundary > 0 && a.boundary <= len(full) {
		return full[a.boundary:]
	}
	return full
}

// contentEvents returns released content events for StreamUsage.Reconstruct,
// rebuilt from the run partition: one event per run carrying only kind and the
// coalesced delta, which were the only fields ever observable through this seam.
func (a *customerEvidenceAccumulator) contentEvents() []aipapi.Event {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.runs) == 0 {
		return nil
	}
	views := map[aipapi.EventKind]string{
		aipapi.EventTextDelta:         a.text.String(),
		aipapi.EventReasoningDelta:    a.reasoning.String(),
		aipapi.EventToolCallArgsDelta: a.toolArgs.String(),
	}
	out := make([]aipapi.Event, len(a.runs))
	for i, run := range a.runs {
		view := views[run.kind]
		out[i] = aipapi.Event{Kind: run.kind, Delta: view[run.off : run.off+run.n]}
	}
	return out
}

// MarkSettled records that customer authority settlement consumed this snapshot.
// Returns false when settlement already ran (once-only).
func (a *customerEvidenceAccumulator) MarkSettled() bool {
	if a == nil {
		return true
	}
	return a.settled.CompareAndSwap(false, true)
}

func (a *customerEvidenceAccumulator) unmarkSettled() {
	if a == nil {
		return
	}
	a.settled.Store(false)
}

// customerPlaneUsageEvent projects usage evidence safe for customer FE egress /
// settlement: provider-billable scopes, provider-reported accounting regardless
// of plane or authority, and all provider money are removed (see
// plane.CustomerPlaneUsageEvent).
func customerPlaneUsageEvent(ev aipapi.Event) aipapi.Event {
	return plane.CustomerPlaneUsageEvent(ev)
}
