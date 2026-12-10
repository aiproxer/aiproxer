package aipruntime

import (
	"context"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
)

// RemoteDecider supplies delegated (remote) authentication decisions for
// the current request only (mirrors the core auth port).
type RemoteDecider interface {
	Decide(ctx context.Context, req sdkauth.InboundCallMeta) (sdkauth.Decision, error)
}
