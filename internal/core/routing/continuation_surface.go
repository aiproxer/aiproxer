package routing

import (
	"context"
	"errors"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// ContinuationSurface is the runtime-observed routing evidence for the attempt
// whose stream is surfaced to the client. Core computes and reports it; the
// frontends own persistence into stored continuation records.
type ContinuationSurface struct {
	CandidateKey       string
	BackendID          string
	Model              string
	ProviderBound      bool
	NativeRequirements []aipcont.NativeRequirement
	// ReasoningDialects lists the reasoning dialects the surfaced attempt can
	// replay, used to label dialect-less streaming reasoning output.
	ReasoningDialects []aipapi.ReasoningDialect
	// Replace marks an observation of a newly opened or pre-output-replaced
	// attempt that supersedes prior surface evidence for the request.
	Replace bool
}

// ContinuationSurfaceObserver observes the surfaced attempt evidence for one
// request. Runtime may notify it again when a pre-output replacement is
// surfaced or when the surfaced attempt produces provider-bound output.
// Implementations must be idempotent and must not block.
type ContinuationSurfaceObserver func(ContinuationSurface)

type continuationSurfaceObserverKey struct{}

// WithContinuationSurfaceObserver installs the per-request observer. A nil
// observer leaves the context unchanged.
func WithContinuationSurfaceObserver(ctx context.Context, observer ContinuationSurfaceObserver) context.Context {
	if ctx == nil || observer == nil {
		return ctx
	}
	return context.WithValue(ctx, continuationSurfaceObserverKey{}, observer)
}

// ContinuationSurfaceObserverFromContext returns the installed observer, if any.
func ContinuationSurfaceObserverFromContext(ctx context.Context) (ContinuationSurfaceObserver, bool) {
	if ctx == nil {
		return nil, false
	}
	observer, ok := ctx.Value(continuationSurfaceObserverKey{}).(ContinuationSurfaceObserver)
	return observer, ok && observer != nil
}

// IsContinuationRejection reports whether err is an admission-stage rejection
// of a stored continuation constraint (pinned lineage or native mismatch).
func IsContinuationRejection(err error) bool {
	return errors.Is(err, ErrContinuationCandidatePinned) || errors.Is(err, ErrContinuationNativeMismatch)
}
