package runtime

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
)

type compactionRequestOpen = func(compaction.PreservationMeta, aipapi.Call) []compaction.Event

type compactionRequestPreviewer interface {
	PreviewRequestWithReuse(compaction.PreservationMeta, aipapi.Call) (compaction.RequestPreview, compactionRequestOpen)
}

type compactionRequestPreview struct {
	preview compaction.RequestPreview
	open    compactionRequestOpen
}

type compactionReleaseDispatch struct {
	meta    compaction.PreservationMeta
	enabled bool
}

// compactionObservers returns the frozen compaction observer slice bound to
// this executor's runtime snapshot. A nil snapshot yields nil (no-op).
func (e *Executor) compactionObservers() []compaction.Observer {
	if e == nil || e.RuntimeSnapshot == nil {
		return nil
	}
	return e.RuntimeSnapshot.CompactionObservers()
}

func (e *Executor) compactionPreservers() []compaction.Preserver {
	if e == nil || e.RuntimeSnapshot == nil {
		return nil
	}
	return e.RuntimeSnapshot.CompactionPreservers()
}

func (e *Executor) compactionServices() compaction.Services {
	services := compaction.Services{}
	if e != nil && e.RuntimeSnapshot != nil {
		services.State = e.RuntimeSnapshot.State()
	}
	if e != nil {
		services.BackgroundAux = e.BackgroundAux
	}
	return services
}

// observeCompactionOpened runs the request-side compaction observation after
// the first upstream B-leg opened successfully for a logical request. Retry/
// failover replacement B-legs never reach this point, so starts and
// fingerprints are recorded exactly once per logical request (requirements
// 3.2, 3.5, 4.6). Observation is fail-open and never alters execution. A
// generation that binds no compaction consumer publishes no detector port at
// all, so this runs only to feed a bound metadata observer or preservation
// consumer; the bound detector stays authoritative for that observation
// epoch's state and pure previews.
func (e *Executor) preparedCompactionMeta(prep *preparedRequest, blegID string, seq int) compaction.PreservationMeta {
	meta := compaction.PreservationMeta{BLegID: blegID, AttemptSeq: seq}
	if prep.identity != nil {
		meta.TraceID, meta.ALegID = prep.identity.traceID, prep.identity.aLeg.ALegID
		if prep.identity.call != nil {
			meta.SessionID = prep.identity.call.Session.AuthoritativeSessionID
		}
	}
	if prep.recvTurnFacts.traceID != "" { //nolint:staticcheck // explicit recvTurnFacts qualification keeps request-attempt AST ratchet counts stable
		meta.TraceID = prep.recvTurnFacts.traceID //nolint:staticcheck // explicit recvTurnFacts qualification keeps request-attempt AST ratchet counts stable
	}
	if prep.recvTurnFacts.aLegID != "" { //nolint:staticcheck // explicit recvTurnFacts qualification keeps request-attempt AST ratchet counts stable
		meta.ALegID = prep.recvTurnFacts.aLegID //nolint:staticcheck // explicit recvTurnFacts qualification keeps request-attempt AST ratchet counts stable
	}
	return meta
}

func (e *Executor) observeCompactionOpened(ctx context.Context, prep *preparedRequest, out openedAttempt) compaction.PreservationMeta {
	binding := compactionBindingOf(prep)
	if e == nil || !binding.active() || prep.identity.call == nil || out.ready == nil {
		return compaction.PreservationMeta{}
	}
	bleg := out.ready.BLeg()
	if bleg.BLegID == "" {
		return compaction.PreservationMeta{}
	}
	meta := e.preparedCompactionMeta(prep, bleg.BLegID, bleg.Seq)
	open := binding.open
	binding.open = nil
	// Observer-only opens (no preserver preview callback) may reuse verified
	// per-item compaction facts through the request memo: the B-leg is open
	// and the final route scope is confirmed at this boundary. Preview-backed
	// opens keep their existing request-local snapshot reuse untouched.
	var releaseCompactionMemo func()
	if open == nil {
		if memoOpen, release, ok := compactionMemoOpen(ctx, binding.detector); ok {
			open = memoOpen
			releaseCompactionMemo = release
		}
	}
	events := safeCompactionRequestOpened(ctx, e.Log, e.ExtensionMetrics, binding.detector, meta, *prep.identity.call, open)
	if releaseCompactionMemo != nil {
		releaseCompactionMemo()
	}
	if len(events) > 0 {
		last := events[len(events)-1]
		meta.TransactionID = last.TransactionID
		meta.RuleID = string(last.RuleID)
		meta.Evidence = last.Evidence
	}
	// The detector commits before content-bearing callbacks. RequestOpened gets
	// isolated callback-local copies because the primary request is already on
	// the wire and cannot be rolled back. Public metadata dispatch is last.
	// fail-open: preserver errors isolated inside with log/metrics, return is always nil
	_ = extensions.RunCompactionPreserverRequestOpened(
		ctx,
		e.Log,
		e.ExtensionMetrics,
		binding.preservers,
		*prep.identity.call,
		events,
		meta,
		e.compactionServices(),
	)
	dispatchCompactionObservers(ctx, e.Log, e.ObserverPanicReports, binding.observers, events)
	return meta
}

func (e *Executor) notifyCompactionOpenFailed(ctx context.Context, prep *preparedRequest) {
	binding := compactionBindingOf(prep)
	if e == nil || !binding.active() {
		return
	}
	// fail-open: preserver errors isolated inside with log/metrics, return is always nil
	_ = extensions.RunCompactionPreserverRequestOpenFailed(
		ctx,
		e.Log,
		e.ExtensionMetrics,
		binding.preservers,
		e.preparedCompactionMeta(prep, "", 0),
		e.compactionServices(),
	)
}

// observeCompactionRelease runs the response-side compaction observation for
// every canonical event actually released by the retry stream. It is called
// from the single final release seam (emitTrafficPTC), so live, gated,
// tool-finalizer, and recovery drains are observed exactly once and the
// returned event is never altered (requirements 3.3, 8.4). The detector is
// committed whenever the generation binds a compaction consumer; dispatch is
// only the optional public side effect. A generation that binds none publishes
// no detector port, so no detection work runs for it.
func (p *responsePipeline) observeCompactionRelease(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, ev aipapi.Event) {
	// The caller ignores the possibly preserved event: this path is observation
	// only, and the released event it observes is rewritten by a preserver only
	// when one is registered.
	_, _ = p.observeCompactionReleaseFinal(ctx, facts, attempt, ev)
}

func (p *responsePipeline) observeCompactionReleaseFinal(ctx context.Context, facts recvTurnFacts, attempt *attemptSession, ev aipapi.Event) (compactionReleaseDispatch, aipapi.Event) {
	return p.observeCompactionReleaseFinalEvidence(ctx, facts.responseEvidence(), attempt, ev)
}

func (p *responsePipeline) observeCompactionReleaseFinalEvidence(ctx context.Context, evidence responseRequestEvidence, attempt *attemptSession, ev aipapi.Event) (compactionReleaseDispatch, aipapi.Event) {
	dispatch, ev := p.preserveCompactionRelease(ctx, evidence, attempt, ev)
	p.commitCompactionRelease(ctx, ev, dispatch)
	return dispatch, ev
}

func (p *responsePipeline) preserveCompactionRelease(ctx context.Context, evidence responseRequestEvidence, attempt *attemptSession, ev aipapi.Event) (compactionReleaseDispatch, aipapi.Event) {
	var dispatch compactionReleaseDispatch
	if p == nil || p.compaction.detector == nil || attempt == nil {
		return dispatch, ev
	}
	preservationMeta := compaction.PreservationMeta{
		TraceID:    evidence.traceID,
		SessionID:  evidence.sessionID,
		ALegID:     evidence.aLegID,
		BLegID:     attempt.bleg.BLegID,
		AttemptSeq: attempt.bleg.Seq,
	}
	preview := safeCompactionPreviewResponse(ctx, p.log, p.extensionMetrics, p.compaction.detector, preservationMeta, ev)
	preservationMeta.TransactionID = preview.TransactionID
	preservationMeta.RuleID = preview.RuleID
	preservationMeta.Evidence = preview.Evidence
	// Completion-only requests can have their committed transaction established
	// by RequestOpened while the later ordinary response has an empty pure
	// preview. Preserve response correlation and use only the request-side
	// transaction/rule/evidence as a fallback in that case.
	if strings.TrimSpace(preservationMeta.TransactionID) == "" {
		fallback := p.compactionOpenMeta
		preservationMeta.TransactionID = fallback.TransactionID
		if preservationMeta.RuleID == "" {
			preservationMeta.RuleID = fallback.RuleID
		}
		if preservationMeta.Evidence == "" {
			preservationMeta.Evidence = fallback.Evidence
		}
	}
	// Pure preview is deliberately before preservation. The callback runner
	// rolls back each failed/panicking/invalid mutation before committed detector
	// observation, so detector and client receive the same final event. The
	// addressable copy is paid only when a preserver is registered.
	if len(p.compaction.preservers) > 0 {
		ev = runCompactionReleasePreservers(ctx, p.log, p.extensionMetrics, p.compaction.preservers, ev, preview, preservationMeta, p.compactionServices)
	}
	dispatch = compactionReleaseDispatch{meta: preservationMeta, enabled: true}
	return dispatch, ev
}

func (p *responsePipeline) commitCompactionRelease(ctx context.Context, ev aipapi.Event, dispatch compactionReleaseDispatch) {
	if !dispatch.enabled {
		return
	}
	events := safeCompactionResponseReleased(ctx, p.log, p.extensionMetrics, p.compaction.detector, dispatch.meta, ev)
	if len(events) > 0 {
		dispatchCompactionObservers(ctx, p.log, p.observerPanicReports, p.compaction.observers, events)
	}
}

// runCompactionReleasePreservers runs the response-release preserver chain on an
// addressable copy of the released event. It lives in its own function so the
// common release path never takes the event's address: doing that inline moved
// the 640-byte canonical event to the heap for every delivered event, while a
// preserver that may replace the event is the only reason the pointer exists.
// fail-open: preserver errors isolated inside with log/metrics, return is always nil
func runCompactionReleasePreservers(
	ctx context.Context,
	log *slog.Logger,
	obs extensions.StageMetrics,
	preservers []compaction.Preserver,
	ev aipapi.Event,
	preview compaction.ResponsePreview,
	meta compaction.PreservationMeta,
	services compaction.Services,
) aipapi.Event {
	_ = extensions.RunCompactionPreserverBeforeResponseRelease(ctx, log, obs, preservers, &ev, preview, meta, services)
	return ev
}

func (p *responsePipeline) notifyCompactionAfterRelease(ctx context.Context, ev aipapi.Event, dispatch compactionReleaseDispatch) {
	if p == nil || !dispatch.enabled {
		return
	}
	// fail-open: preserver errors isolated inside with log/metrics, return is always nil
	_ = extensions.RunCompactionPreserverAfterResponseRelease(
		ctx,
		p.log,
		p.extensionMetrics,
		p.compaction.preservers,
		ev,
		dispatch.meta,
		p.compactionServices,
	)
}

func isolateCompactionDetectorFailure(ctx context.Context, log *slog.Logger, obs extensions.StageMetrics, operation string, err error) {
	if err == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if pe, ok := errors.AsType[*safety.PanicError](err); ok {
		if log != nil {
			attrs := []slog.Attr{
				slog.String("operation", operation),
				slog.String("outcome", "panic"),
			}
			attrs = append(attrs, safety.PanicSlogFieldAttrs(pe)...)
			attrs = safety.AppendPanicStackAttr(attrs, pe)
			log.LogAttrs(ctx, slog.LevelWarn, "compaction detector failed (fail-open)", attrs...)
		}
	} else if log != nil {
		// Do not include detector error text: it may contain prompt or content.
		log.WarnContext(ctx, "compaction detector failed (fail-open)", "operation", operation, "outcome", "error")
	}
	if obs != nil {
		obs.IncFailOpenSkip(extensions.MetricsStageCompactionPreservation)
	}
}

func safeCompactionRequestOpened(ctx context.Context, log *slog.Logger, obs extensions.StageMetrics, d CompactionDetector, meta compaction.PreservationMeta, call aipapi.Call, open compactionRequestOpen) (events []compaction.Event) {
	if d == nil {
		return nil
	}
	v, err := safety.CallValue(safety.BoundaryExtension, "compaction_detector_request_opened", func() ([]compaction.Event, error) {
		if open != nil {
			return open(meta, call), nil
		}
		return d.RequestOpened(meta, call), nil
	})
	if err != nil {
		isolateCompactionDetectorFailure(ctx, log, obs, "request_opened", err)
		return nil
	}
	return v
}

func safeCompactionResponseReleased(ctx context.Context, log *slog.Logger, obs extensions.StageMetrics, d CompactionDetector, meta compaction.PreservationMeta, ev aipapi.Event) (events []compaction.Event) {
	if d == nil {
		return nil
	}
	v, err := safety.CallValue(safety.BoundaryExtension, "compaction_detector_response_released", func() ([]compaction.Event, error) {
		return d.ResponseReleased(meta, ev), nil
	})
	if err != nil {
		isolateCompactionDetectorFailure(ctx, log, obs, "response_released", err)
		return nil
	}
	return v
}

func safeCompactionPreviewRequest(ctx context.Context, log *slog.Logger, obs extensions.StageMetrics, d CompactionDetector, meta compaction.PreservationMeta, call aipapi.Call) compactionRequestPreview {
	none := compactionRequestPreview{preview: compaction.RequestPreview{Kind: compaction.PreviewNone}}
	if d == nil {
		return none
	}
	v, err := safety.CallValue(safety.BoundaryExtension, "compaction_detector_preview_request", func() (compactionRequestPreview, error) {
		if reusable, ok := d.(compactionRequestPreviewer); ok {
			preview, open := reusable.PreviewRequestWithReuse(meta, call)
			return compactionRequestPreview{preview: preview, open: open}, nil
		}
		return compactionRequestPreview{preview: d.PreviewRequest(meta, call)}, nil
	})
	if err != nil {
		isolateCompactionDetectorFailure(ctx, log, obs, "preview_request", err)
		return none
	}
	return v
}

func safeCompactionPreviewResponse(ctx context.Context, log *slog.Logger, obs extensions.StageMetrics, d CompactionDetector, meta compaction.PreservationMeta, ev aipapi.Event) (preview compaction.ResponsePreview) {
	if d == nil {
		return compaction.ResponsePreview{Kind: compaction.PreviewNone}
	}
	v, err := safety.CallValue(safety.BoundaryExtension, "compaction_detector_preview_response", func() (compaction.ResponsePreview, error) {
		return d.PreviewResponse(meta, ev), nil
	})
	if err != nil {
		isolateCompactionDetectorFailure(ctx, log, obs, "preview_response", err)
		return compaction.ResponsePreview{Kind: compaction.PreviewNone}
	}
	return v
}
