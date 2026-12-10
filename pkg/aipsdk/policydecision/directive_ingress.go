package policydecision

import (
	"context"
	"slices"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type (
	directiveIngressKey     struct{}
	directiveIngressBinding struct {
		mu       sync.Mutex
		call     *aipapi.Call
		complete bool
		shape    []aipapi.AuthorityOccurrence
		items    bool
	}
)

// ExecuteWithDirectiveIngress passes source coverage to the selected executor.
// Executors owning generation selection can bind the evidence after selection;
// other executors retain the exact-call binding.
func ExecuteWithDirectiveIngress(ctx context.Context, executor interface {
	Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error)
}, call *aipapi.Call, complete bool,
) (aipapi.EventStream, error) {
	if e, ok := executor.(interface {
		ExecuteWithDirectiveIngress(context.Context, *aipapi.Call, bool) (aipapi.EventStream, error)
	}); ok {
		return e.ExecuteWithDirectiveIngress(ctx, call, complete)
	}
	return executor.Execute(WithDirectiveIngress(ctx, call, complete), call)
}

// WithDirectiveIngress binds trusted source-role/placement coverage to the exact
// accepted call about to enter Execute. It is not a client metadata assertion.
// Attach only after all frontend transformations; it is consumed before cloning.
func WithDirectiveIngress(ctx context.Context, call *aipapi.Call, complete bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var shape []aipapi.AuthorityOccurrence
	if complete {
		if call != nil {
			shape = aipapi.AuthorityOccurrences(*call)
		}
		complete = shape != nil
	}
	return context.WithValue(ctx, directiveIngressKey{}, &directiveIngressBinding{call: call, complete: complete, shape: shape, items: call != nil && call.HasItemAuthority()})
}

// TakeDirectiveIngress consumes source coverage once. A different call, missing
// binding, or canceled invocation is unavailable. Consumption drops the borrowed
// call pointer, including on mismatch, so retained contexts do not retain input.
func TakeDirectiveIngress(ctx context.Context, call *aipapi.Call) bool {
	if ctx == nil {
		return false
	}
	binding, _ := ctx.Value(directiveIngressKey{}).(*directiveIngressBinding)
	if binding == nil {
		return false
	}
	binding.mu.Lock()
	defer binding.mu.Unlock()
	complete := ctx.Err() == nil && call != nil && binding.call == call && binding.complete && binding.items == call.HasItemAuthority() && slices.Equal(binding.shape, aipapi.AuthorityOccurrences(*call))
	binding.call, binding.complete, binding.shape = nil, false, nil
	return complete
}
