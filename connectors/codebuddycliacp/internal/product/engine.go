package product

import (
	"context"
	"slices"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// Engine is the connector's runtime backend. It owns the shared subprocess
// backend and the live ACP model inventory.
type Engine struct {
	open      func(context.Context, *aipapi.Call) (aipapi.ManagedEventStream, error)
	closeFn   func() error
	exeCache  *acp.ExecutableCache
	exePath   string
	Inventory modelinventory.Provider
	spec      *codebuddySpec
}

// ResolvedExecutable reports the executable resolved at construction.
func (e *Engine) ResolvedExecutable() string {
	if e == nil {
		return ""
	}
	return e.exePath
}

// ExecutableCache returns the instance-owned lookup cache.
func (e *Engine) ExecutableCache() *acp.ExecutableCache {
	if e == nil {
		return nil
	}
	return e.exeCache
}

// SupportsReasoning reports the hint for the selected model or verified default.
func (e *Engine) SupportsReasoning(model string) bool {
	return e.spec.SupportsReasoning(e.spec.ResolveModel(model))
}

// Open starts or reuses the conversation runtime for one call.
func (e *Engine) Open(ctx context.Context, call *aipapi.Call) (aipapi.ManagedEventStream, error) {
	if call != nil && slices.Contains(aipapi.RequiredCapabilities(*call), aipapi.CapabilityVision) {
		return nil, &aipapi.RejectError{Reason: "CodeBuddy ACP does not support image input"}
	}
	stream, err := e.open(ctx, call)
	return stream, classifyCodeBuddyRPC(err)
}

// Close terminates every runtime the connector owns.
func (e *Engine) Close() error {
	if e.closeFn == nil {
		return nil
	}
	return e.closeFn()
}
