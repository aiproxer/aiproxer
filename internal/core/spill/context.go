package spill

import "context"

type releaseCallbackKey struct{}

// WithReleaseCallback registers the request spill session's release function
// for the runtime's commit-time release point. The callback must be safe to
// call more than once; Session.Close is. It lives in this package rather
// than internal/stdhttp/contract (with the ledger injection) because the
// runtime cannot import that package without an import cycle.
func WithReleaseCallback(ctx context.Context, release func()) context.Context {
	if release == nil {
		return ctx
	}
	return context.WithValue(ctx, releaseCallbackKey{}, release)
}

// ReleaseCallback returns the registered spill release function, or nil when
// the request carries none.
func ReleaseCallback(ctx context.Context) func() {
	if ctx == nil {
		return nil
	}
	release, _ := ctx.Value(releaseCallbackKey{}).(func())
	return release
}
