package runtime

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func joinAttemptCleanupError(first, next error) error {
	if first == nil {
		return next
	}
	if next == nil {
		return first
	}
	return errors.Join(first, next)
}

func (a *attemptSession) finishAttemptCleanup(ctx context.Context) error {
	var errs []error
	runGuarded("attempt_evidence_release", &errs, func() {
		_, _ = a.billingEvidenceDrain()
		_, _ = a.economicEvidenceDrain()
		_ = a.drainLocalBoundaryObservations(time.Now().UTC())
	})
	runGuarded("attempt_economic_flush", &errs, func() {
		_ = a.flushEconomicCheckpointsAtTerminal(ctx)
	})
	runGuarded("attempt_financial_release", &errs, a.financial.release)
	runGuarded("attempt_transport_release", &errs, a.transport.release)
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

func (a *attemptSession) logAttemptEvidenceDrainFailure(ctx context.Context, err error) error {
	log := a.evidenceLogger()
	if log == nil || err == nil {
		return nil
	}
	return safety.Call(safety.BoundaryWorker, "backend_stream_drain_diagnostic", func() error {
		log.ErrorContext(ctx, "isolated backend evidence drain failure", "error", err)
		return nil
	})
}

func (a *attemptSession) cancelAttemptStream(ctx context.Context, cmd sdkterminal.Command, cause aipapi.CancelCause, slot *innerStreamSlot) aipapi.CancelResult {
	if slot == nil || slot.stream == nil {
		return aipapi.CancelResult{Mode: aipapi.CancelModeNone}
	}
	inner := slot.stream
	drainErr := safety.Call(safety.BoundaryBackend, "backend_stream_drain_before_cancel", func() error {
		return a.drainClosedTurnProviderUsage(ctx, cmd, slot)
	})
	result, cancelErr := safety.CallValue(safety.BoundaryBackend, "backend_stream_cancel", func() (aipapi.CancelResult, error) {
		return inner.Cancel(ctx, cause), nil
	})
	result.Err = joinAttemptCleanupError(result.Err, joinAttemptCleanupError(drainErr, cancelErr))
	return result
}

func (a *attemptSession) observeAttemptCancellation(ctx context.Context, evidence attemptEvidence, cause aipapi.CancelCause, result aipapi.CancelResult, inner aipapi.ManagedEventStream, requested bool) error {
	return safety.Call(safety.BoundaryWorker, "backend_stream_cancel_telemetry", func() error {
		obs := a.recordCancellationTelemetry(cause, result, inner, requested)
		a.logAttemptCanceled(ctx, evidence, obs)
		return nil
	})
}

func (a *attemptSession) logAttemptClosePanic(ctx context.Context, evidence attemptEvidence, pe *safety.PanicError) {
	if a.finalStreamObs == nil || a.finalStreamObs.Log == nil {
		return
	}
	traceID, aLegID := strings.TrimSpace(evidence.TraceID), strings.TrimSpace(evidence.ALegID)
	if traceID == "" {
		traceID = strings.TrimSpace(a.traceID)
	}
	if aLegID == "" {
		aLegID = strings.TrimSpace(a.bleg.ALegID)
	}
	logCtx := diag.EnsureCallDiag(ctx, traceID, aLegID)
	attrs := diag.IsolatedCrashAttrs(logCtx, pe, diag.CrashAttrOpts{
		AttrOpts:   diag.AttrOpts{CallID: traceID, BLegID: a.bleg.BLegID},
		AttemptSeq: int(a.bleg.Seq),
	})
	attrs = diag.AppendIsolatedCrashStack(attrs, pe)
	a.finalStreamObs.Log.LogAttrs(logCtx, slog.LevelError, "isolated_panic_backend_stream_close", attrs...)
}
