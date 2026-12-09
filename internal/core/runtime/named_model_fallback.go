package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type modelFallbackObserver interface {
	OnModelFallback(routing.ModelFallbackReason)
}

func (tx *attemptTx) observeModelFallbackDispatch(ctx context.Context, primary routing.Primary, openErr error) {
	if !tx.openInvoked || tx.failures == nil || tx.failures.progress == nil {
		return
	}
	fallback := tx.failures.progress.modelFallback
	if fallback.Reason == "" || isPreparedSendNotDispatched(openErr) {
		return
	}
	// An open error may come from local serialization or a transport failure
	// with unknown delivery. A provider answer proves dispatch on failure.
	if openErr != nil {
		if _, answered := aipapi.ProviderAnswerStatus(openErr); !answered {
			return
		}
	}
	tx.e.recordModelFallback(ctx, fallback, primary)
}

func (e *Executor) recordModelFallback(ctx context.Context, fallback routing.ModelFallback, primary routing.Primary) {
	if e.Log != nil {
		e.Log.WarnContext(ctx, "requested model fell back to default route",
			"requested_model", fallback.Requested,
			"effective_model", primary.WireModel(),
			"backend", primary.Backend,
			"reason", string(fallback.Reason))
	}
	if sink, ok := e.Metrics.(modelFallbackObserver); ok {
		sink.OnModelFallback(fallback.Reason)
	}
}
