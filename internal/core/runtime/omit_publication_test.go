package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/steering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
)

// omitReleasePolicy separates speculative validation from actual acceptance:
// ValidateRelease never reserves, AcceptRelease reserves a started tool name
// only when it allows. denyAccept models a late binding denial that preflight
// cannot see.
type omitReleasePolicy struct {
	denyAccept bool

	validates   int
	acceptCalls int
	reserved    map[string]bool
	handledIDs  []string
}

func (*omitReleasePolicy) ID() string                        { return "omit-release" }
func (*omitReleasePolicy) Order() int                        { return 10000 }
func (*omitReleasePolicy) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func (p *omitReleasePolicy) Handle(_ context.Context, ev aipapi.ToolEvent, meta toolpolicy.Meta, _ toolpolicy.Services) (toolpolicy.Decision, error) {
	p.handledIDs = append(p.handledIDs, ev.ToolCallID)
	if meta.Approval == nil {
		return toolpolicy.DecisionDeny, nil
	}
	return toolpolicy.DecisionAllow, nil
}

func (p *omitReleasePolicy) ValidateRelease(_ context.Context, _ aipapi.Event, meta toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	p.validates++
	if meta.Approval == nil {
		return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionDeny}, nil
	}
	return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionAllow}, nil
}

func (p *omitReleasePolicy) AcceptRelease(_ context.Context, ev aipapi.Event, meta toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	p.acceptCalls++
	if meta.Approval == nil || p.denyAccept {
		return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionDeny}, nil
	}
	if ev.Kind == aipapi.EventToolCallStarted {
		if p.reserved == nil {
			p.reserved = make(map[string]bool)
		}
		p.reserved[ev.ToolName] = true
	}
	return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionAllow}, nil
}

type omitPubTurn struct {
	*pendingRealStream
	policy  *omitReleasePolicy
	sink    *contractDecisionSink
	traffic *contractTraffic
}

func newOmitPubTurn(t *testing.T, events []aipapi.Event, gates []completion.Gate, policy *omitReleasePolicy, counter accountingstream.Counter) *omitPubTurn {
	t.Helper()
	f := newPendingRealStream(t, pendingRealOptions{events: events, gates: gates, counter: counter, observer: true})
	t.Cleanup(func() { _ = f.stream.Close() })
	turn := policydecision.NewTurn(policydecision.TurnFacts{})
	f.stream.facts.recvViews.PolicyTurn = turn
	ctx := f.stream.facts.projectContext(t.Context(), nil)
	f.attempt.toolFinal = newTurnToolCallAssembler(ctx, []toolcall.Finalizer{omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
		if call.ToolCallID == "call-denied" {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}
		return tooltoolPass(), nil
	}}}, 65536, []aipapi.ToolDef{{Name: "read"}})
	f.attempt.toolValidation = f.attempt.toolFinal.validation
	sink := &contractDecisionSink{}
	traffic := &contractTraffic{}
	f.pipe.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{FeaturePlanes: freezeBundle(testFeatureBundle{ToolCallPolicies: []toolpolicy.Policy{policy}, CompletionGates: gates}), TrafficObserver: traffic, PolicyObserver: sink})
	f.pipe.bus = hooks.New(hooks.Config{})
	return &omitPubTurn{pendingRealStream: f, policy: policy, sink: sink, traffic: traffic}
}

func tooltoolPass() toolcall.Result { return toolcall.Result{Action: toolcall.ActionPass} }

const (
	omitPubDeniedArgs = `{"path":"denied-secret-long"}`
	omitPubKeptArgs   = `{"path":"k"}`
)

func omitPubLifecycle(id, args string) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: "read"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: args},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: id},
	}
}

func omitPubMixedEvents() []aipapi.Event {
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	denied := omitPubLifecycle("call-denied", omitPubDeniedArgs)
	kept := omitPubLifecycle("call-kept", omitPubKeptArgs)
	events = append(events, denied[0], kept[0], denied[1], kept[1], denied[2], kept[2])
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	return events
}

func omitPubToolIDs(events []aipapi.Event) []string {
	var out []string
	for _, ev := range events {
		if ev.Kind == aipapi.EventToolCallStarted {
			out = append(out, ev.ToolCallID)
		}
	}
	return out
}

func omitPubFinishes(events []aipapi.Event) []aipapi.Event {
	var out []aipapi.Event
	for _, ev := range events {
		if ev.Kind == aipapi.EventResponseFinished {
			out = append(out, ev)
		}
	}
	return out
}

func assertOmitPubNoFinishNoSuccess(t *testing.T, turn *omitPubTurn, released []aipapi.Event) {
	t.Helper()
	if got := omitPubFinishes(released); len(got) != 0 {
		t.Fatalf("released a successful finish %v on failed release", pendingRealLabels(got))
	}
	if turn.observer != nil && turn.observer.finishes > 0 && turn.observer.outcome == response.OutcomeSuccessReleased {
		t.Fatalf("observer recorded success on failed release: outcome=%v finishes=%d", turn.observer.outcome, turn.observer.finishes)
	}
	if got := turn.pipe.pendingPreparedSnapshot(); got != nil {
		t.Fatal("pending candidate survived withdrawal")
	}
}

func assertOmitPubDeniedAbsent(t *testing.T, turn *omitPubTurn, released []aipapi.Event) {
	t.Helper()
	for _, ev := range released {
		if ev.ToolCallID == "call-denied" {
			t.Fatalf("omitted call fragment released: %v", pendingRealLabels(released))
		}
	}
	for _, id := range turn.policy.handledIDs {
		if id == "call-denied" {
			t.Fatal("omitted call reached release Handle")
		}
	}
	for _, ev := range turn.pipe.seenEventsCopy() {
		if ev.ToolCallID == "call-denied" {
			t.Fatal("omitted call entered released history")
		}
	}
}

func TestOmitPublication_OrdinaryMixedOmitAndKeptPublishes(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	turn := newOmitPubTurn(t, omitPubMixedEvents(), nil, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("mixed ordinary drain err=%v released=%v", err, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	if got := omitPubToolIDs(released); len(got) != 1 || got[0] != "call-kept" {
		t.Fatalf("released tools=%v want [call-kept] (%v)", got, pendingRealLabels(released))
	}
	if got := omitPubFinishes(released); len(got) != 1 {
		t.Fatalf("finishes=%d want exactly 1 (%v)", len(got), pendingRealLabels(released))
	}
	if policy.acceptCalls != 3 || !policy.reserved["read"] {
		t.Fatalf("actual accepts=%d reserved=%v want 3/{read} (validates=%d)", policy.acceptCalls, policy.reserved, policy.validates)
	}
	if turn.observer.outcome != response.OutcomeSuccessReleased {
		t.Fatalf("observer outcome=%v want success", turn.observer.outcome)
	}
}

func TestOmitPublication_OrdinaryTextOnlyFinishNormalized(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events,
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "kept answer"},
		aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"},
	)
	turn := newOmitPubTurn(t, events, nil, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("text-only ordinary drain err=%v released=%v", err, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	finishes := omitPubFinishes(released)
	if len(finishes) != 1 {
		t.Fatalf("finishes=%d want 1 (%v)", len(finishes), pendingRealLabels(released))
	}
	if finishes[0].FinishReason != "" {
		t.Fatalf("delivered text-only finish reason=%q want normalized empty (stale tool_calls)", finishes[0].FinishReason)
	}
}

// The mandatory secure-session record is written before authority
// finalization on the ordinary path; it must carry the normalized
// text-only finish the client receives, not the stale tool_calls reason.
func TestOmitPublication_OrdinaryTextOnlyFinishRecordedNormalized(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events,
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "kept answer"},
		aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"},
	)
	turn := newOmitPubTurn(t, events, nil, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil
	recorder := &pendingFailingRecorder{}
	turn.pipe.secureSessionRecorder = recorder

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("text-only ordinary drain err=%v released=%v", err, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	finishes := omitPubFinishes(released)
	if len(finishes) != 1 || finishes[0].FinishReason != "" {
		t.Fatalf("delivered finishes=%v want one normalized finish", finishes)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	found := false
	for i, kind := range recorder.kinds {
		if kind != aipapi.EventResponseFinished {
			continue
		}
		found = true
		if strings.Contains(recorder.payload[i], `"finish_reason":"tool_calls"`) {
			t.Fatalf("secure record kept stale tool finish: %s", recorder.payload[i])
		}
	}
	if !found {
		t.Fatalf("finish was never recorded: kinds=%v", recorder.kinds)
	}
}

func TestOmitPublication_OrdinaryBlankAfterOmitDeniedNoFinish(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	turn := newOmitPubTurn(t, events, nil, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("blank-after-omit err=%v released=%v", err, pendingRealLabels(released))
	}
	pde := aipapi.PolicyDecisionErrorFrom(err)
	if pde == nil || pde.ClientMessage != "Tool proposals were withheld by policy." {
		t.Fatalf("blank-after-omit error=%v want withheld policy denial", err)
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	assertOmitPubNoFinishNoSuccess(t, turn, released)
}

func TestOmitPublication_BlankDenialIsFinalAndNotRecorded(t *testing.T) {
	for _, gated := range []bool{false, true} {
		var gates []completion.Gate
		if gated {
			gates = privateOmitGate()
		}
		events := append(omitPubLifecycle("call-denied", omitPubDeniedArgs), aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
		turn := newOmitPubTurn(t, events, gates, &omitReleasePolicy{}, nil)
		turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil
		rec := &pendingFailingRecorder{}
		turn.pipe.secureSessionRecorder = rec
		_, err := turn.drain(t)
		if !errors.Is(err, aipapi.ErrPolicyDenied) {
			t.Fatalf("gated=%v: %v", gated, err)
		}
		for _, k := range rec.kinds {
			if k == aipapi.EventResponseFinished {
				t.Errorf("gated=%v: recorded undelivered finish", gated)
			}
		}
		if !turn.term.finished() {
			t.Errorf("gated=%v: stream still open", gated)
		}
		if _, err := turn.stream.Recv(t.Context()); !errors.Is(err, io.EOF) {
			t.Errorf("gated=%v: next receive: %v", gated, err)
		}
	}
}

func TestOmitPublication_RequiredSteerCancelDuringOmitKeepsCause(t *testing.T) {
	turn := newOmitPubTurn(t, omitPubLifecycle("call-denied", `{}`), nil, &omitReleasePolicy{}, nil)
	turn.term.supportsContinuation = true
	turn.term.steeringWriterFactory = func(context.Context, string, SteeringWriterResolver) (steering.Writer, error) {
		return nil, errors.New("no persistence in fixture")
	}
	turn.term.conversationReader = &staticReader{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requiredArmed bool
	assembler := newTurnToolCallAssembler(turn.stream.facts.projectContext(ctx, nil), []toolcall.Finalizer{
		omitStubFin{id: "early-required-steer", decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			req := correctionReq()
			req.Required = true
			return toolcall.Result{Action: toolcall.ActionSteer, Steer: &req}, nil
		}},
		omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			requiredArmed = turn.attempt.requiredSteer()
			cancel()
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}},
	}, 65536, []aipapi.ToolDef{{Name: "read"}})
	turn.attempt.toolFinal = assembler
	turn.attempt.toolValidation = assembler.validation
	for range 8 {
		if _, err := turn.stream.Recv(ctx); err != nil {
			if !requiredArmed {
				t.Fatalf("required steer was not armed before cancellation")
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Recv err=%v, want context.Canceled", err)
			}
			return
		}
	}
	t.Fatal("no error")
}

func TestOmitPublication_OrdinaryHeldToolLateAcceptDenialWithdraws(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{denyAccept: true}
	turn := newOmitPubTurn(t, omitPubMixedEvents(), nil, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("late denial err=%v released=%v", err, pendingRealLabels(released))
	}
	if policy.validates == 0 {
		t.Fatal("preflight validation never ran; late-denial fixture did not exercise preflight")
	}
	if policy.acceptCalls == 0 {
		t.Fatal("actual Accept never ran; fixture did not exercise actual release")
	}
	if len(policy.reserved) != 0 {
		t.Fatalf("denied release reserved source effects: %v", policy.reserved)
	}
	if got := omitPubToolIDs(released); len(got) != 0 {
		t.Fatalf("released tools=%v on late denial (%v)", got, pendingRealLabels(released))
	}
	// Non-tool lifecycle frames released before the held tool are already
	// client-visible; the guarantee is that no tool fragment or finish is.
	if turn.traffic.released != len(released) {
		t.Fatalf("traffic released=%d released=%d (all released must be pre-tool non-tool frames)", turn.traffic.released, len(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	assertOmitPubNoFinishNoSuccess(t, turn, released)
}

func privateOmitGate() []completion.Gate {
	return []completion.Gate{&pendingDrainGate{out: completion.Outcome{Kind: completion.OutcomePassOriginal}}}
}

func TestOmitPublication_PrivateMixedOmitAndKeptPublishes(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	turn := newOmitPubTurn(t, omitPubMixedEvents(), privateOmitGate(), policy, nil)

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("mixed private drain err=%v released=%v accepts=%d validates=%d", err, pendingRealLabels(released), policy.acceptCalls, policy.validates)
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	if got := omitPubToolIDs(released); len(got) != 1 || got[0] != "call-kept" {
		t.Fatalf("released tools=%v want [call-kept] (%v)", got, pendingRealLabels(released))
	}
	if got := omitPubFinishes(released); len(got) != 1 || got[0].FinishReason != "tool_calls" {
		t.Fatalf("finishes=%v want one tool_calls finish (%v)", got, pendingRealLabels(released))
	}
	if policy.acceptCalls != 3 || !policy.reserved["read"] {
		t.Fatalf("actual accepts=%d reserved=%v want 3/{read} (validates=%d)", policy.acceptCalls, policy.reserved, policy.validates)
	}
	if policy.validates <= policy.acceptCalls {
		t.Fatalf("preflight validates=%d must exceed accepts=%d (preflight is not acceptance)", policy.validates, policy.acceptCalls)
	}
	if turn.observer.outcome != response.OutcomeSuccessReleased {
		t.Fatalf("observer outcome=%v want success", turn.observer.outcome)
	}
}

func TestOmitPublication_PrivateTextOnlyResultFinishNormalized(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	turn := newOmitPubTurn(t, events, privateOmitGate(), policy, nil)

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("private text-only drain err=%v released=%v", err, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	if got := omitPubToolIDs(released); len(got) != 0 {
		t.Fatalf("released tools=%v want none (%v)", got, pendingRealLabels(released))
	}
	finishes := omitPubFinishes(released)
	if len(finishes) != 1 || finishes[0].FinishReason != "" {
		t.Fatalf("finishes=%v want one normalized finish (%v)", finishes, pendingRealLabels(released))
	}
	if pendingRealCountText(released, pendingRealResult) != 1 {
		t.Fatalf("private result text count=%d want 1 (%v)", pendingRealCountText(released, pendingRealResult), pendingRealLabels(released))
	}
}

func TestOmitPublication_PrivateHeldToolLateAcceptDenialWithdrawsNoSuccess(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{denyAccept: true}
	turn := newOmitPubTurn(t, omitPubMixedEvents(), privateOmitGate(), policy, nil)

	released, err := turn.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("private late denial err=%v released=%v validates=%d accepts=%d", err, pendingRealLabels(released), policy.validates, policy.acceptCalls)
	}
	if policy.validates == 0 {
		t.Fatal("preflight validation never ran in private path")
	}
	if policy.acceptCalls == 0 {
		t.Fatal("actual Accept never ran in private drain")
	}
	if len(policy.reserved) != 0 {
		t.Fatalf("preflight or denied accept reserved source effects: %v (validates=%d accepts=%d)", policy.reserved, policy.validates, policy.acceptCalls)
	}
	if got := omitPubToolIDs(released); len(got) != 0 {
		t.Fatalf("released tools=%v on late denial (%v)", got, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	assertOmitPubNoFinishNoSuccess(t, turn, released)
}

func TestOmitPublication_GateReplacementTextOnlyFinishNormalized(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	replacement := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "gate answer"},
		{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"},
	}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	gates := []completion.Gate{&contractReplaceGate{events: replacement}}
	turn := newOmitPubTurn(t, events, gates, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("gate replacement text drain err=%v released=%v", err, pendingRealLabels(released))
	}
	assertOmitPubDeniedAbsent(t, turn, released)
	if pendingRealCountText(released, "gate answer") != 1 {
		t.Fatalf("replacement text missing (%v)", pendingRealLabels(released))
	}
	finishes := omitPubFinishes(released)
	if len(finishes) != 1 {
		t.Fatalf("finishes=%d want 1 (%v)", len(finishes), pendingRealLabels(released))
	}
	if finishes[0].FinishReason != "" {
		t.Fatalf("delivered gate-replacement finish reason=%q want normalized empty", finishes[0].FinishReason)
	}
}

func TestOmitPublication_GateReplacementToolWithoutReceiptDenied(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	replacement := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	replacement = append(replacement, omitPubLifecycle("call-kept", omitPubKeptArgs)...)
	replacement = append(replacement, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished})
	gates := []completion.Gate{&contractReplaceGate{events: replacement}}
	turn := newOmitPubTurn(t, events, gates, policy, nil)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("replacement tool err=%v released=%v", err, pendingRealLabels(released))
	}
	if policy.acceptCalls != 0 || len(policy.reserved) != 0 {
		t.Fatalf("receiptless replacement accepted/reserved: accepts=%d reserved=%v", policy.acceptCalls, policy.reserved)
	}
	if got := omitPubToolIDs(released); len(got) != 0 {
		t.Fatalf("released tools=%v want none (%v)", got, pendingRealLabels(released))
	}
	assertOmitPubNoFinishNoSuccess(t, turn, released)
}

func TestOmitPublication_PrivateCancellationAfterUsageWithdrawsNoFinish(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	turn := newOmitPubTurn(t, omitPubMixedEvents(), privateOmitGate(), policy, nil)
	turn.pipe.streamUsage = accountingstream.New(&pendingRealCollector{
		callCount: accountingapp.CountResult{InputTokens: 13, TotalTokens: 13},
		outCount:  accountingapp.CountResult{OutputTokens: 5, TotalTokens: 18},
	})

	var released []aipapi.Event
	sawUsage := false
	for range 32 {
		ev, err := turn.stream.Recv(t.Context())
		if err != nil {
			t.Fatalf("drain before cancel err=%v released=%v", err, pendingRealLabels(released))
		}
		released = append(released, ev)
		if ev.Kind == aipapi.EventUsageDelta {
			sawUsage = true
			break
		}
		if ev.Kind == aipapi.EventResponseFinished {
			t.Fatalf("finish arrived before usage/cancel point (%v)", pendingRealLabels(released))
		}
	}
	if !sawUsage {
		t.Fatalf("never reached staged usage; released=%v", pendingRealLabels(released))
	}
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := turn.stream.Recv(cancelled); err == nil {
		t.Fatal("cancelled receive accepted delivery after staged usage")
	}
	assertOmitPubNoFinishNoSuccess(t, turn, released)
	_ = turn.stream.Close()
	if turn.observer.finishes == 0 || turn.observer.outcome == response.OutcomeSuccessReleased {
		t.Fatalf("observer after cancel+close finishes=%d outcome=%v want non-success", turn.observer.finishes, turn.observer.outcome)
	}
}

// omitUsageCounter counts only tool-argument bytes present in the events the
// customer reconstruction is actually handed, so omitted args cannot be counted
// unless the pipeline incorrectly feeds them in.
type omitUsageCounter struct {
	mu        sync.Mutex
	lastIDs   []string
	lastBytes int
	calls     int
}

func (c *omitUsageCounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{InputTokens: 13, TotalTokens: 13}, nil
}

func (c *omitUsageCounter) CountOutput(_ context.Context, in accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.lastIDs = nil
	c.lastBytes = 0
	for _, ev := range in.Events {
		if ev.Kind == aipapi.EventToolCallArgsDelta {
			c.lastIDs = append(c.lastIDs, ev.ToolCallID)
			c.lastBytes += len(ev.Delta)
		}
	}
	return accountingapp.CountResult{OutputTokens: c.lastBytes, TotalTokens: 13 + c.lastBytes}, nil
}

func omitPubProviderUsage() aipapi.Event {
	return aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 100, OutputTokens: 50, TotalTokens: 150,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		CostNanoUnits: 99, Currency: "USD", CostSource: string(aipapi.UsageSourceProviderReported), CostPresent: true,
		RawUsageJSON: `{"provider":"usage"}`,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
			ProviderAccountKey: "provider-account-key", ProviderRequestID: "provider-request-id", ProviderChargeID: "provider-charge-id",
			ServiceContext: "provider-service-context", DedupeKey: "provider-dedupe-key",
			Tokenizer:                    aipapi.TokenizerRef{Type: "provider-tokenizer", ID: "tok-1", Version: "v1", Source: "provider", ModelUsed: "gpt-test"},
			InputTokensExcludeCacheRead:  true,
			InputTokensExcludeCacheWrite: true,
		},
	}
}

func TestOmitPublication_UsageProviderPreservedSynthesizedExcludesOmitted(t *testing.T) {
	t.Parallel()
	for _, private := range []bool{false, true} {
		name := "ordinary"
		if private {
			name = "private"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			policy := &omitReleasePolicy{}
			counter := &omitUsageCounter{}
			events := omitPubMixedEvents()
			// Insert real provider usage just before the finish.
			events = append(events[:len(events)-1], omitPubProviderUsage(), events[len(events)-1])
			var gates []completion.Gate
			if private {
				gates = privateOmitGate()
			}
			turn := newOmitPubTurn(t, events, gates, policy, counter)
			if !private {
				turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil
			}

			released, err := turn.drain(t)
			if !errors.Is(err, io.EOF) {
				t.Fatalf("usage drain err=%v released=%v", err, pendingRealLabels(released))
			}
			assertOmitPubDeniedAbsent(t, turn, released)
			// Actual provider evidence is preserved exactly once. On the
			// ordinary route it is the authority snapshot; on the private
			// gated route the operator snapshot intentionally retains its
			// pre-publication quantity, so preservation is the held provider
			// delta delivered once in the batch.
			if !private {
				authority := turn.pipe.lastAuthorityUsageSnapshot()
				if authority.InputTokens != 100 || authority.OutputTokens != 50 {
					t.Fatalf("authority usage=%d/%d want provider 100/50 (no duplication, no suppression)", authority.InputTokens, authority.OutputTokens)
				}
			} else {
				providerSeen := 0
				for _, ev := range released {
					if ev.Kind == aipapi.EventUsageDelta && ev.InputTokens == 100 && ev.OutputTokens == 50 {
						providerSeen++
					}
				}
				if providerSeen != 1 {
					t.Fatalf("provider usage delivered %d times want exactly 1 (%v)", providerSeen, pendingRealLabels(released))
				}
			}
			// Synthesized customer reconstruction only ever saw the kept call.
			// Settlement reconstructs customer usage only when a frontend-
			// ingress holder can consume the egress fact, so on the ordinary
			// route drive that reconstruction explicitly with ingress present.
			if !private {
				ctx := withMeteringHolder(context.Background(), frontendIngressHolderForInput(t, nil))
				_ = turn.pipe.resolveCustomerUsageForTerminal(ctx, turn.pipe.lastAuthorityUsageSnapshot(), requestTerminalFacts{})
			}
			counter.mu.Lock()
			lastIDs, lastBytes := append([]string(nil), counter.lastIDs...), counter.lastBytes
			counter.mu.Unlock()
			for _, id := range lastIDs {
				if id == "call-denied" {
					t.Fatalf("customer reconstruction was fed omitted args: ids=%v", lastIDs)
				}
			}
			if lastBytes != len(omitPubKeptArgs) {
				t.Fatalf("customer reconstruction args bytes=%d want kept-only %d (ids=%v)", lastBytes, len(omitPubKeptArgs), lastIDs)
			}
			// Exactly one synthesized client usage carries provider-reported
			// quantities on the ordinary route (100/50) instead of the local
			// reconstruction (13/kept-only); the provider delta is separate. The
			// private gated route still refreshes its customer preview from the
			// accepted candidate content.
			if !private {
				synthesized := 0
				for _, ev := range released {
					if ev.Kind == aipapi.EventUsageDelta && ev.Accounting.Plane == aipapi.UsagePlaneClientVisible {
						synthesized++
						if ev.InputTokens != 100 || ev.OutputTokens != 50 {
							t.Fatalf("synthesized client usage=%d/%d want provider 100/50", ev.InputTokens, ev.OutputTokens)
						}
					}
				}
				if synthesized != 1 {
					t.Fatalf("synthesized client usage count=%d want 1 (%v)", synthesized, pendingRealLabels(released))
				}
			} else {
				synthesized := 0
				for _, ev := range released {
					if ev.Kind == aipapi.EventUsageDelta && ev.InputTokens == 13 {
						synthesized++
						if ev.OutputTokens != len(omitPubKeptArgs) {
							t.Fatalf("synthesized usage output=%d want kept-only %d", ev.OutputTokens, len(omitPubKeptArgs))
						}
					}
				}
				if synthesized != 1 {
					t.Fatalf("synthesized client usage count=%d want 1 (%v)", synthesized, pendingRealLabels(released))
				}
			}
			if got := omitPubFinishes(released); len(got) != 1 {
				t.Fatalf("finishes=%d want 1 (%v)", len(got), pendingRealLabels(released))
			}
		})
	}
}

func TestOmitPublication_CustomerUsageFallbackNeverImportsProviderUsage(t *testing.T) {
	t.Parallel()

	policy := &omitReleasePolicy{}
	counter := &omitUsageCounter{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "kept"})
	events = append(events, omitPubProviderUsage(), aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "stop"})
	turn := newOmitPubTurn(t, events, nil, policy, counter)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	if _, err := turn.drain(t); !errors.Is(err, io.EOF) {
		t.Fatalf("usage drain err=%v", err)
	}
	turn.pipe.bindCustomerUsage(func(context.Context, string, []aipapi.Event) aipapi.Event {
		return aipapi.Event{}
	})
	customer := turn.pipe.resolveCustomerUsageForTerminal(context.Background(), turn.pipe.lastAuthorityUsageSnapshot(), requestTerminalFacts{})
	assertEmptyCustomerShell(t, customer)
	assertRuntimeCustomerPlaneClean(t, customer)
}

// A blank turn left by omission is policy-denied, but the provider usage the
// backend already incurred must still be finalized and settled exactly once
// through the failed-terminal path rather than dropped at the chokepoint.
func TestOmitPublication_BlankAfterOmitUsageSettled(t *testing.T) {
	t.Parallel()
	policy := &omitReleasePolicy{}
	counter := &omitUsageCounter{}
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	events = append(events, omitPubLifecycle("call-denied", omitPubDeniedArgs)...)
	events = append(events, omitPubProviderUsage())
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"})
	turn := newOmitPubTurn(t, events, nil, policy, counter)
	turn.attempt.controlCapture, turn.attempt.controlOutcome = nil, nil

	released, err := turn.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("blank drain err=%v released=%v", err, pendingRealLabels(released))
	}
	_ = turn.stream.Close()
	assertOmitPubDeniedAbsent(t, turn, released)
	assertOmitPubNoFinishNoSuccess(t, turn, released)
	authority := turn.pipe.lastAuthorityUsageSnapshot()
	if authority.InputTokens != 100 || authority.OutputTokens != 50 {
		t.Fatalf("authority usage=%d/%d want provider 100/50 (suppressed instead of settled)", authority.InputTokens, authority.OutputTokens)
	}
	if got := turn.auth.settleCalls.Load(); got != 1 {
		t.Fatalf("authority settles=%d want 1", got)
	}
	if !turn.term.accountingFinalized() {
		t.Fatal("blank omitted turn did not finalize accounting")
	}
}
