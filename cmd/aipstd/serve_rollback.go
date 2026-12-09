package main

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
)

// serveHostCloseTimeout bounds the post-BuildHost host close, including the
// host-owned tracing flush that runs last.
const serveHostCloseTimeout = 12 * time.Second

// closeServeHostAfterBuild handles failure before the generation worker takes ownership.
func closeServeHostAfterBuild(ctx context.Context, host *runtimebundle.Host) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveHostCloseTimeout)
	defer cancel()
	return host.Close(cleanupCtx)
}
