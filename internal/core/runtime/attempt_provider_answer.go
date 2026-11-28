package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// providerAnswerClassFromError derives the candidate durable fact from an
// attempt error. Only an adapter error that proves the provider received the
// request and answered with an HTTP error status yields a class; transport
// failures, timeouts and cancellations never do.
func providerAnswerClassFromError(err error) usageevidence.ProviderAnswerClass {
	status, ok := aipapi.ProviderAnswerStatus(err)
	if !ok {
		return usageevidence.ProviderAnswerNone
	}
	return usageevidence.ProviderAnswerClassForStatus(status)
}

// providerAnswerClassForLeg keeps a candidate provider-answer fact only when
// the terminal leg is still a pre-output failure: the attempt produced no
// client-visible output, and the leg is failed and unsurfaced. A failure after
// output began, or any served attempt, keeps no answer.
func providerAnswerClassForLeg(candidate usageevidence.ProviderAnswerClass, committed bool, outcome usageevidence.LegOutcome, surfaced usageevidence.SurfacedState) usageevidence.ProviderAnswerClass {
	if candidate == usageevidence.ProviderAnswerNone || committed ||
		outcome != usageevidence.LegOutcomeFailed || surfaced != usageevidence.SurfacedNo {
		return usageevidence.ProviderAnswerNone
	}
	return candidate
}

// terminalProviderAnswerClass resolves the durable fact for one terminal leg.
// An explicit candidate (an open failure, whose rollback evidence carries no
// raw error) wins; otherwise the adapter error on the evidence supplies it.
func terminalProviderAnswerClass(evidence attemptEvidence, leg usageevidence.CallLegUsageRecord) usageevidence.ProviderAnswerClass {
	candidate := evidence.ProviderAnswerClass
	if candidate == usageevidence.ProviderAnswerNone {
		candidate = providerAnswerClassFromError(evidence.Err)
	}
	return providerAnswerClassForLeg(candidate, evidence.Committed, leg.Outcome, leg.Surfaced)
}

// rollbackOpenFailureWithProviderAnswer records one pre-output backend Open
// failure that the provider answered with an HTTP error status. It mirrors
// rollbackSimple's terminal evidence exactly, including the context-derived
// error fallback, and adds only the neutral provider-answer fact, so no
// cancellation, record or release behaviour changes.
func (tx *attemptTx) rollbackOpenFailureWithProviderAnswer(ctx context.Context, rel usagelimit.ReleaseKind, outcome usageevidence.LegOutcome, class usageevidence.ProviderAnswerClass) {
	if tx == nil || tx.completed {
		return
	}
	var rErr error
	if ctx != nil {
		rErr = ctx.Err()
	}
	tx.rollback(ctx, sdkterminal.CommandBackendOpenFailure, attemptEvidence{
		Command:             sdkterminal.CommandBackendOpenFailure,
		ReleaseKind:         rel,
		LegOutcome:          outcome,
		Usage:               emptyOperatorUsageShell(),
		Err:                 rErr,
		TraceID:             tx.reqFacts.traceID,
		ALegID:              tx.reqFacts.aLegID,
		StartedAt:           tx.openStartedAt,
		ProviderAnswerClass: class,
	})
}
