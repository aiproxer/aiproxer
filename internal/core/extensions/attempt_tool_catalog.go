package extensions

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type effectiveToolCatalogCtxKey struct{}

// WithEffectiveToolCatalog attaches the final effective tool catalog of one
// attempt for its attempt-scoped final-stream observation. The runtime owns
// the catalog; observers must treat it as read-only. An attached nil or empty
// slice records an attempt that offered no tools; callers must not attach the
// catalog when the attempt's catalog is unknown, so the boolean returned by
// [EffectiveToolCatalogFromContext] distinguishes the two cases.
func WithEffectiveToolCatalog(ctx context.Context, catalog []aipapi.ToolDef) context.Context {
	if ctx == nil {
		ctx = context.TODO()
	}
	return context.WithValue(ctx, effectiveToolCatalogCtxKey{}, catalog)
}

// EffectiveToolCatalogFromContext returns the final effective tool catalog
// attached by the runtime for this attempt's final-stream observers. The
// boolean reports whether the attempt attached one.
func EffectiveToolCatalogFromContext(ctx context.Context) ([]aipapi.ToolDef, bool) {
	if ctx == nil {
		return nil, false
	}
	catalog, ok := ctx.Value(effectiveToolCatalogCtxKey{}).([]aipapi.ToolDef)
	return catalog, ok
}
