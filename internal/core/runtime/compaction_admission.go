package runtime

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// compactionTurnAdmitter is the optional, structural per-turn admission
// capability of a compaction preserver. Core consumes it without requiring the
// feature tree to import internal/core. Admission receives the caller's
// context and the borrowed view, so it resolves exactly the policy its
// callbacks resolve. A preserver that does not implement it keeps the legacy
// always-admitted behavior.
type compactionTurnAdmitter interface {
	AdmitCompactionTurn(context.Context, session.SessionView) bool
}

// compactionTurnDetector is the optional per-A-leg observation-epoch capability
// of a detector. The value is opaque because infrastructure detectors must not
// import internal/core; core asserts it back to CompactionDetector. A detector
// that does not implement it keeps the legacy shared-history behavior.
type compactionTurnDetector interface {
	ForTurn(aLegID string, active bool) any
}

// compactionTurnBinding is the frozen per-turn selection of compaction
// consumers and the detector epoch they observe through. It is decided once at
// prepare and carried through open, failed-open, response, and continuation.
type compactionTurnBinding struct {
	detector   CompactionDetector
	preservers []compaction.Preserver
	observers  []compaction.Observer
	open       compactionRequestOpen
}

func (b *compactionTurnBinding) active() bool {
	return b != nil && b.detector != nil
}

// prepareCompactionTurn decides whether compaction work participates in this
// logical request and, when it does, freezes the selected consumers and the
// per-A-leg detector epoch. It runs once per logical request before the primary
// request opens.
func (e *Executor) prepareCompactionTurn(ctx context.Context, view session.SessionView, policyLabels map[string]string, traceID, aLegID string, call *aipapi.Call) *compactionTurnBinding {
	if e == nil || e.CompactionDetector == nil || call == nil {
		return nil
	}
	if ctx != nil && execctx.AuxiliaryDepth(ctx) > 0 {
		if e.Log != nil {
			e.Log.DebugContext(ctx, "compaction before-request skipped", "reason", "auxiliary_depth", "trace_id", traceID, "a_leg_id", aLegID)
		}
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		if e.Log != nil {
			e.Log.DebugContext(ctx, "compaction before-request skipped", "reason", "context_canceled", "trace_id", traceID, "a_leg_id", aLegID)
		}
		return nil
	}
	if strings.TrimSpace(aLegID) == "" {
		if e.Log != nil {
			e.Log.DebugContext(ctx, "compaction before-request skipped", "reason", "empty_a_leg_id", "trace_id", traceID)
		}
		return nil
	}
	meta := compaction.PreservationMeta{
		TraceID:   traceID,
		ALegID:    aLegID,
		SessionID: call.Session.AuthoritativeSessionID,
	}

	preservers := e.compactionPreservers()
	observers := e.compactionObservers()
	if len(preservers) == 0 && !hasCompactionObserver(observers) {
		// A production generation without a consumer publishes no detector
		// port. A detector injected with no consumer therefore comes from a
		// focused harness or a custom host; keep its legacy observation.
		return &compactionTurnBinding{detector: e.CompactionDetector}
	}

	view.Labels = mergeCompactionPolicyLabels(view.Labels, policyLabels)
	admitted := e.admittedCompactionPreservers(ctx, view, preservers)
	active := len(admitted) > 0 || hasCompactionObserver(observers)
	detector := e.compactionDetectorForTurn(ctx, aLegID, active)
	if !active || detector == nil {
		return nil
	}

	binding := &compactionTurnBinding{detector: detector, preservers: admitted, observers: observers}
	if len(admitted) == 0 {
		return binding
	}
	ctx = session.WithSessionView(ctx, view)

	result := safeCompactionPreviewRequest(ctx, e.Log, e.ExtensionMetrics, detector, meta, *call)
	preview := result.preview
	meta.TransactionID = preview.TransactionID
	meta.RuleID = preview.RuleID
	meta.Evidence = preview.Evidence
	// fail-open: preserver errors isolated inside with log/metrics, return is always nil
	_ = extensions.RunCompactionPreserverBeforeRequest(
		ctx,
		e.Log,
		e.ExtensionMetrics,
		admitted,
		call,
		preview,
		meta,
		e.compactionServices(),
	)
	binding.open = result.open
	return binding
}

// compactionDetectorForTurn pins the detector epoch for the turn. An inactive
// turn clears only the admission epoch reference and returns no detector view.
func (e *Executor) compactionDetectorForTurn(ctx context.Context, aLegID string, active bool) CompactionDetector {
	scoped, ok := e.CompactionDetector.(compactionTurnDetector)
	if !ok || scoped == nil {
		if !active {
			return nil
		}
		return e.CompactionDetector
	}
	raw, err := safetyCallForTurn(scoped, aLegID, active)
	if err != nil {
		if e.Log != nil {
			e.Log.WarnContext(ctx, "compaction turn epoch failed (detection skipped)", "outcome", "isolated")
		}
		if e.ExtensionMetrics != nil {
			e.ExtensionMetrics.IncFailOpenSkip(extensions.MetricsStageCompactionPreservation)
		}
		return nil
	}
	if !active {
		return nil
	}
	if view, ok := raw.(CompactionDetector); ok && view != nil {
		return view
	}
	return e.CompactionDetector
}

func safetyCallForTurn(scoped compactionTurnDetector, aLegID string, active bool) (view any, err error) {
	defer func() {
		if recover() != nil {
			view, err = nil, errors.New("compaction turn epoch failed")
		}
	}()
	return scoped.ForTurn(aLegID, active), nil
}

// admittedCompactionPreservers keeps unknown preservers admitted and filters
// only preservers that explicitly decline this turn. Each preserver is asked
// exactly once; the common all-kept and none-kept cases return the original
// slice or nil without allocating.
func (e *Executor) admittedCompactionPreservers(ctx context.Context, view session.SessionView, preservers []compaction.Preserver) []compaction.Preserver {
	if len(preservers) == 0 {
		return nil
	}
	var kept []compaction.Preserver
	declinedAt := -1
	for i, p := range preservers {
		admitted := e.admitsCompactionPreserver(ctx, view, p)
		if declinedAt < 0 {
			if admitted {
				continue
			}
			// First declined entry: every earlier entry was admitted. Their
			// prefix is materialised only when a later admitted entry needs a
			// filtered slice, so an all-declined turn still allocates nothing.
			declinedAt = i
			continue
		}
		if !admitted {
			continue
		}
		if kept == nil {
			kept = make([]compaction.Preserver, 0, len(preservers))
			kept = append(kept, preservers[:declinedAt]...)
		}
		kept = append(kept, p)
	}
	if declinedAt < 0 {
		return preservers
	}
	if kept == nil {
		if declinedAt == 0 {
			return nil
		}
		return preservers[:declinedAt]
	}
	return kept
}

func (e *Executor) admitsCompactionPreserver(ctx context.Context, view session.SessionView, p compaction.Preserver) bool {
	if p == nil {
		return false
	}
	admitter, ok := p.(compactionTurnAdmitter)
	if !ok || admitter == nil {
		return true
	}
	admitted, panicked := admitCompactionTurn(ctx, admitter, view)
	if panicked {
		if e.Log != nil {
			e.Log.WarnContext(ctx, "compaction turn admission panicked (feature skipped)", "outcome", "panic")
		}
		if e.ExtensionMetrics != nil {
			e.ExtensionMetrics.IncFailOpenSkip(extensions.MetricsStageCompactionPreservation)
		}
		return false
	}
	return admitted
}

// admitCompactionTurn isolates a feature admission panic without running any
// content work. The recover avoids an allocation on the normal path.
func admitCompactionTurn(ctx context.Context, admitter compactionTurnAdmitter, view session.SessionView) (admitted bool, panicked bool) {
	defer func() {
		if recover() != nil {
			admitted, panicked = false, true
		}
	}()
	return admitter.AdmitCompactionTurn(ctx, view), false
}

// mergeCompactionPolicyLabels composes the trusted label set compaction policy
// reads: the effective-policy labels first, then the session-open upserts, which
// win. That is exactly how the execctx session view the preservation callbacks
// observe is built, so the gate and the callbacks resolve one policy from one
// label set and cannot disagree. It returns the caller's map when there is
// nothing to merge, so a turn without effective-policy labels pays nothing.
func mergeCompactionPolicyLabels(sessionLabels, policyLabels map[string]string) map[string]string {
	if len(policyLabels) == 0 {
		return sessionLabels
	}
	merged := make(map[string]string, len(policyLabels)+len(sessionLabels))
	maps.Copy(merged, policyLabels)
	maps.Copy(merged, sessionLabels)
	return merged
}

func hasCompactionObserver(observers []compaction.Observer) bool {
	for _, observer := range observers {
		if observer != nil {
			return true
		}
	}
	return false
}

func compactionBindingOf(prep *preparedRequest) *compactionTurnBinding {
	if prep == nil || prep.identity == nil {
		return nil
	}
	return prep.identity.compaction
}
