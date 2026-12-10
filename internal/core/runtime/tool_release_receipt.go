package runtime

import (
	"context"
	"crypto/sha256"
	"reflect"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type toolReleaseState struct {
	current *toolReleaseFragment
}

// Receipt identity is the private attempt binding, never provider-supplied identity.
// The queue owns each fragment; none is recovered by matching event values.
type queuedReleaseEvent struct {
	event   aipapi.Event
	receipt *toolReleaseFragment
}

func queueReleaseEvents(events []aipapi.Event, receipts []*toolReleaseFragment) []queuedReleaseEvent {
	if events == nil {
		return nil
	}
	queue := make([]queuedReleaseEvent, len(events))
	for i, event := range events {
		queue[i] = queuedReleaseEvent{event: event, receipt: receiptAt(receipts, i)}
	}
	return queue
}

func snapshotReleaseEvents(queue []queuedReleaseEvent) ([]aipapi.Event, []*toolReleaseFragment) {
	if queue == nil {
		return nil, nil
	}
	events := make([]aipapi.Event, len(queue))
	var receipts []*toolReleaseFragment
	for i, entry := range queue {
		events[i] = entry.event
		if entry.receipt != nil {
			if receipts == nil {
				receipts = make([]*toolReleaseFragment, len(queue))
			}
			receipts[i] = entry.receipt
		}
	}
	return events, receipts
}

func popReleaseEvent(queue *[]queuedReleaseEvent) queuedReleaseEvent {
	head := (*queue)[0]
	(*queue)[0] = queuedReleaseEvent{}
	*queue = (*queue)[1:]
	if len(*queue) == 0 {
		*queue = nil
	}
	return head
}

type toolValidationState struct {
	id   string
	turn *policydecision.Turn
}

type toolReleaseFragment struct {
	owner    *toolValidationState
	event    aipapi.Event
	meta     toolcall.Meta
	approval toolpolicy.Approval
	next     *int
}

func newToolValidationState(id string, turn *policydecision.Turn) *toolValidationState {
	if id == "" {
		return nil
	}
	return &toolValidationState{id: id, turn: turn}
}

func (a *toolCallAssembler) bindingFailure(ctx context.Context, evidence *toolcall.ValidationEvidence) error {
	if !a.denialPublished {
		a.denialPublished = true
		extensions.PublishToolValidation(ctx, a.binding, toolpolicy.DecisionDeny, evidence, false)
	}
	return toolReleaseDenied()
}

func (a *toolCallAssembler) publishToolOmission(ctx context.Context, evidence *toolcall.ValidationEvidence) {
	extensions.PublishToolValidation(ctx, a.binding, toolpolicy.DecisionDeny, evidence, false)
}

func toolReleaseDenied() error {
	return toolReleaseDeniedWithMessage("tool call validation denied")
}

func toolReleaseDeniedWithMessage(clientMessage string) error {
	return aipapi.NewPolicyDeniedError(feature.StageIDToolEventReaction, "tool-validation", "tool_validation_denied", "denied", clientMessage, nil)
}

func selectTurnFinalizers(ctx context.Context, fs []toolcall.Finalizer) ([]toolcall.Finalizer, string, error) {
	out := make([]toolcall.Finalizer, 0, len(fs))
	binding := ""
	bindingIndex := -1
	for _, f := range toolcall.MaterializeSorted(fs) {
		v, ok := f.(toolcall.TurnValidator)
		if !ok {
			out = append(out, f)
			continue
		}
		enrolled, err := safety.CallValue(safety.BoundaryExtension, "tool_validation_enroll", func() (bool, error) { return v.ToolCallValidation(ctx) })
		if err != nil {
			return nil, "", toolReleaseDenied()
		}
		if !enrolled {
			continue
		}
		req, ok := f.(toolcall.BufferingRequirement)
		if !ok {
			return nil, "", toolReleaseDenied()
		}
		spec, err := safety.CallValue(safety.BoundaryExtension, "tool_validation_bound", func() (toolcall.BufferingSpec, error) { return req.ToolCallBufferingRequirement(), nil })
		if err != nil || spec.Validate() != nil || spec.MaxArgsBytes == 0 || spec.Overflow != toolcall.OverflowReject || spec.Completeness != toolcall.CompletenessMandatory || binding != "" {
			return nil, "", toolReleaseDenied()
		}
		// Applicability cannot narrow a binding lifecycle requirement.
		if _, ok := f.(toolcall.BufferingApplicability); ok {
			return nil, "", toolReleaseDenied()
		}
		binding = f.ID()
		bindingIndex = len(out)
		out = append(out, f)
	}
	if binding != "" && (bindingIndex != len(out)-1 || policydecision.TurnFromContext(ctx) == nil) {
		return nil, "", toolReleaseDenied()
	}
	return out, binding, nil
}

func (a *toolCallAssembler) certify(events []aipapi.Event, name string, args []byte, meta toolcall.Meta) {
	if a.binding == "" {
		return
	}
	next := new(int)
	digest := sha256.Sum256(args)
	for i, ev := range events {
		a.drainReceipts[len(a.drainReceipts)-len(events)+i] = &toolReleaseFragment{
			owner: a.validation, event: ev.Clone(), next: next, meta: toolcall.Meta{TraceID: meta.TraceID, ALegID: meta.ALegID, BLegID: meta.BLegID, AttemptSeq: meta.AttemptSeq},
			approval: toolpolicy.Approval{FinalizerID: a.binding, ToolCallID: ev.ToolCallID, ToolName: name, ArgsDigest: digest, FragmentIndex: i, FragmentCount: len(events)},
		}
	}
}

func (r *toolReleaseFragment) matches(a *toolCallAssembler, ev aipapi.Event, ordered bool) bool {
	return a != nil && r.matchesValidation(a.validation, ev, ordered)
}

func (r *toolReleaseFragment) matchesValidation(v *toolValidationState, ev aipapi.Event, ordered bool) bool {
	return r != nil && r.owner == v && (!ordered || *r.next == r.approval.FragmentIndex) && reflect.DeepEqual(r.event, ev)
}

func protectedToolEvent(ev aipapi.Event) bool {
	switch ev.Kind {
	case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventToolCallFinished:
		return true
	}
	// Check the payload too: a late participant cannot hide a tool in a malformed
	// item envelope. Such an event never has an assembler receipt.
	return ev.Item != nil && ev.Item.ToolCall != nil
}

func (a *toolCallAssembler) validateBindingEvent(ev aipapi.Event) error {
	if a.binding == "" {
		return nil
	}
	if !protectedToolEvent(ev) {
		return nil
	}
	if ev.Item != nil || ev.CustomTool || ev.ToolCallID == "" || (ev.Kind != aipapi.EventToolCallArgsDelta && ev.Delta != "") {
		return toolReleaseDenied()
	}
	buf, active := a.active[ev.ToolCallID]
	_, done := a.completed[ev.ToolCallID]
	switch ev.Kind {
	case aipapi.EventToolCallStarted:
		if active || done || ev.ToolName == "" {
			return toolReleaseDenied()
		}
	case aipapi.EventToolCallArgsDelta, aipapi.EventToolCallFinished:
		if !active || (ev.ToolName != "" && ev.ToolName != buf.name) {
			return toolReleaseDenied()
		}
	}
	return nil
}

func (a *toolCallAssembler) popCertifiedDrain() (aipapi.Event, *toolReleaseFragment, bool) {
	if a == nil || len(a.drain) == 0 {
		return aipapi.Event{}, nil, false
	}
	var receipt *toolReleaseFragment
	if len(a.drainReceipts) > 0 {
		receipt = a.drainReceipts[0]
		a.drainReceipts[0] = nil
		a.drainReceipts = a.drainReceipts[1:]
	}
	ev, ok := a.popDrain()
	return ev, receipt, ok
}

func (p *responsePipeline) checkToolRelease(ctx context.Context, evidence responseRequestEvidence, attempt *attemptSession, ev aipapi.Event, receipt *toolReleaseFragment, preflight, committed bool) error {
	v := attempt.toolValidation
	if v == nil || !protectedToolEvent(ev) {
		return nil
	}
	deny := func() error {
		extensions.PublishToolValidation(ctx, v.id, toolpolicy.DecisionDeny, nil, committed)
		return toolReleaseDenied()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if v.turn == nil || policydecision.TurnFromContext(ctx) != v.turn || !receipt.matchesValidation(v, ev, !preflight) || receipt.meta.TraceID != evidence.traceID || receipt.meta.ALegID != evidence.aLegID || receipt.meta.BLegID != attempt.bleg.BLegID || receipt.meta.AttemptSeq != attempt.bleg.Seq {
		return deny()
	}
	meta := toolpolicy.Meta{TraceID: evidence.traceID, ALegID: evidence.aLegID, BLegID: attempt.bleg.BLegID, AttemptSeq: attempt.bleg.Seq}
	approval := receipt.approval
	meta.Approval = &approval
	views := evidence.views
	meta.Principal, meta.Scope, meta.Session, meta.Workspace = views.Principal, views.Scope, views.Session, views.Workspace
	if p.runtimeSnapshot != nil {
		if err := extensions.RunToolReleaseStage(ctx, p.runtimeSnapshot.ToolCallPoliciesExecution(), ev, meta, preflight, committed); err != nil {
			return err
		}
	}
	if !preflight {
		*receipt.next++
	}
	return nil
}

func validCompletedJSON(args []byte) bool { return jsoncodec.Valid(args) }

func receiptAt(in []*toolReleaseFragment, i int) *toolReleaseFragment {
	if i < 0 || i >= len(in) {
		return nil
	}
	return in[i]
}

func prependEmptyReceipts(in []*toolReleaseFragment, n int) []*toolReleaseFragment {
	return append(make([]*toolReleaseFragment, n), slices.Clone(in)...)
}
