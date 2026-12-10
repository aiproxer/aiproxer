package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

// ExecuteWithDirectiveIngress binds source coverage at the selected generation's
// execution boundary, only when that generation consumes directive evidence.
func (e *Executor) ExecuteWithDirectiveIngress(ctx context.Context, call *aipapi.Call, complete bool) (aipapi.EventStream, error) {
	if e != nil && e.RuntimeSnapshot.NeedsDirectiveEvidence() {
		ctx = policydecision.WithDirectiveIngress(ctx, call, complete)
	}
	return e.Execute(ctx, call)
}

func (e *Executor) beginDirectiveEvidence(ctx context.Context, call *aipapi.Call) context.Context {
	if ctx == nil {
		return ctx
	}
	if policydecision.TurnFromContext(ctx) != nil {
		ctx = policydecision.WithDirectiveOwnership(ctx, policydecision.DirectiveOwnership{})
	}
	ctx = policydecision.WithDirectiveReporter(ctx, nil)
	var state *conversationprojection.DirectiveState
	if call != nil && e != nil && e.RuntimeSnapshot.NeedsDirectiveEvidence() {
		source := policydecision.TakeDirectiveIngress(ctx, call)
		state = conversationprojection.NewDirectiveState(*call, source)
	} else {
		policydecision.TakeDirectiveIngress(ctx, nil)
	}
	return conversationprojection.WithDirectiveState(ctx, state)
}
