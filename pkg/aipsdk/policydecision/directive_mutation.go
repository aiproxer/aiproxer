package policydecision

import (
	"context"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// DirectiveMove reports the survival of one existing occurrence across a trusted
// transformation. A matching string or client-authored item ID is not a report.
type DirectiveMove struct{ From, To DirectivePosition }

// DirectiveMutation reports one trusted invocation's actual accepted emissions
// and lineage. Runners discard reports from failed, canceled or late invocations.
// PreservesExisting certifies unchanged coordinates for prior owned occurrences
// not explicitly moved. Source fidelity is independent of ownership preservation.
type DirectiveMutation struct {
	Emitted                []DirectivePosition
	Moved                  []DirectiveMove
	PreservesExisting      bool
	PreservesSourceMapping bool
}

type (
	directiveReporterKey     struct{}
	directiveReporterBinding struct {
		turn   *Turn
		report func(DirectiveMutation) bool
	}
)

// WithDirectiveReporter installs a runner-owned invocation-local receipt sink.
// The runner must close the sink when the invocation ends and accept receipts
// only with the validated mutation. This function publishes no policy facts.
func WithDirectiveReporter(ctx context.Context, report func(DirectiveMutation) bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, directiveReporterKey{}, directiveReporterBinding{turn: TurnFromContext(ctx), report: report})
}

// ReportDirectiveMutation supplies detached content-free receipts. It is a no-op
// without the trusted capture scope, after cancellation, or in a different turn.
// Producers must report actual construction/preservation, never recognize text.
// A malformed receipt sends an empty nonpreserving receipt to invalidate the
// runner's invocation, while returning false to the producer.
func ReportDirectiveMutation(ctx context.Context, report DirectiveMutation) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	binding, ok := ctx.Value(directiveReporterKey{}).(directiveReporterBinding)
	if !ok || binding.report == nil || binding.turn == nil || binding.turn != TurnFromContext(ctx) {
		return false
	}
	if len(report.Emitted) > aipapi.MaxItems || len(report.Moved) > aipapi.MaxItems {
		binding.report(DirectiveMutation{})
		return false
	}
	invalid := false
	for _, pos := range report.Emitted {
		if !validDirectivePosition(pos) {
			invalid = true
		}
	}
	for _, move := range report.Moved {
		if !validDirectivePosition(move.From) || !validDirectivePosition(move.To) {
			invalid = true
		}
	}
	if invalid {
		binding.report(DirectiveMutation{})
		return false
	}
	report.Emitted = slices.Clone(report.Emitted)
	report.Moved = slices.Clone(report.Moved)
	return binding.report(report)
}

func validDirectivePosition(pos DirectivePosition) bool {
	return pos.Region >= DirectiveRegionItems && pos.Region <= DirectiveRegionInstructions && pos.Index >= 0 && pos.Index < aipapi.MaxItems
}
