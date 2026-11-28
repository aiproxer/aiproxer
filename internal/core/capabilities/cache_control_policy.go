package capabilities

import "context"

type strictCacheControlKey struct{}

// WithStrictCacheControl attaches the operator's strict cache-control policy.
func WithStrictCacheControl(ctx context.Context) context.Context {
	return context.WithValue(ctx, strictCacheControlKey{}, true)
}

// StrictCacheControl reports whether cache-control loss must be refused.
func StrictCacheControl(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	strict, _ := ctx.Value(strictCacheControlKey{}).(bool)
	return strict
}
