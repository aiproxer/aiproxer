package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	accountingobs "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/observability"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
)

// ErrIngressCountUnavailable is the sentinel for a strict ingress-count
// refusal. Callers classify it through [IsIngressCountUnavailable] to render an
// honest, retryable failure class instead of an opaque internal error.
var ErrIngressCountUnavailable = errors.New("ingress token count unavailable")

// ingressCountUnavailableError carries a bounded reason class only. It never
// carries prompt content, part payloads, or wrapped tokenizer text, because the
// classification travels to a client-visible outcome.
type ingressCountUnavailableError struct {
	reasonClass accountingobs.Reason
}

func (e *ingressCountUnavailableError) Error() string {
	if e == nil {
		return ErrIngressCountUnavailable.Error()
	}
	return fmt.Sprintf("%s: %s policy refuses an unmeasurable ingress count (%s)",
		ErrIngressCountUnavailable.Error(), accountingpreflight.ModeStrict, e.reasonClass)
}

func (e *ingressCountUnavailableError) Unwrap() error { return ErrIngressCountUnavailable }

// IsIngressCountUnavailable reports whether err is (or wraps) the strict
// ingress-count refusal.
func IsIngressCountUnavailable(err error) bool {
	return errors.Is(err, ErrIngressCountUnavailable)
}

func (e *Executor) recordIngressCountUnavailable(ctx context.Context, reason accountingobs.Reason, refused bool) {
	effect := "served_with_unknown_count"
	if refused {
		effect = "refused"
	}
	diag.LogDecision(ctx, e.Log, "token_accounting_ingress_count_unavailable",
		diag.AttrOpts{CallID: requestIDFromMeteringHolder(ctx)},
		slog.String("reason_class", string(reason)),
		slog.String("preflight_mode", string(e.Preflight.Mode())),
		slog.String("effect", effect),
		slog.String("counting_plane", string(accountingobs.PlaneClientVisible)),
	)
	e.recordIngressCountObservation(ctx, reason)
}

func (e *Executor) recordIngressCountObservation(ctx context.Context, reason accountingobs.Reason) {
	if e == nil || e.TokenAccountingObservability == nil {
		return
	}
	// The ingress checkpoint may not know the backend or model yet. Both label
	// values are bounded: an unknown one uses the same "unknown" sentinel the
	// metric adapter already folds empty values into.
	backend, model := "unknown", "unknown"
	if holder := meteringHolderFrom(ctx); holder != nil && holder.FrontendIngress != nil {
		if v := strings.TrimSpace(holder.FrontendIngress.Public.BackendID); v != "" {
			backend = v
		}
		if v := strings.TrimSpace(holder.FrontendIngress.Public.Model); v != "" {
			model = v
		}
	}
	obs, err := accountingobs.NewObservation(accountingobs.Input{
		Labels: accountingobs.Labels{
			Backend:   backend,
			Model:     model,
			Plane:     accountingobs.PlaneClientVisible,
			Source:    accountingobs.SourceLocalTokenizer,
			Authority: accountingobs.AuthorityAdvisory,
		},
		Status:            accountingobs.StatusUnavailable,
		UnavailableReason: string(reason),
		OccurredAt:        e.now(),
	})
	if err != nil {
		return
	}
	e.TokenAccountingObservability.Record(obs)
}

// classifyIngressCountReason maps a counting failure onto the bounded reason
// vocabulary the observation and the log use.
func classifyIngressCountReason(err error) accountingobs.Reason {
	switch {
	case err == nil:
		return accountingobs.ReasonUnknown
	case errors.Is(err, context.Canceled):
		return accountingobs.ReasonCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return accountingobs.ReasonDeadlineExceeded
	case strings.Contains(strings.ToLower(err.Error()), "unsupported"):
		return accountingobs.ReasonUnsupportedModel
	default:
		return accountingobs.ReasonProviderUnavailable
	}
}

func requestIDFromMeteringHolder(ctx context.Context) string {
	holder := meteringHolderFrom(ctx)
	if holder == nil || holder.FrontendIngress == nil {
		return ""
	}
	return strings.TrimSpace(holder.FrontendIngress.Public.Correlation.RequestID)
}
