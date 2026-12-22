package runtime

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

const bindingSteerInstruction = "call an offered tool instead"

func bindingRequiredSteerResult() toolcall.Result {
	return toolcall.Result{
		Action: toolcall.ActionSteer,
		Steer: &toolcall.SteerRequest{
			Instruction: bindingSteerInstruction,
			TurnBudget:  1,
			Required:    true,
		},
		ReasonCode: "argument_denied",
		Decision:   omitEvidence(),
	}
}

// bindingSteerGate records each assembler consultation and returns its
// scripted decision. Attempt withholding belongs to the production gate and is
// exercised by the continuation tests, not reproduced here.
type bindingSteerGate struct {
	accept   func(call int) bool
	calls    int
	names    []string
	requests []toolcall.SteerRequest
}

func (g *bindingSteerGate) admit(name, _ string, req toolcall.SteerRequest) bool {
	g.calls++
	g.names = append(g.names, name)
	g.requests = append(g.requests, req)
	return g.accept == nil || g.accept(g.calls)
}

func bindingSteerDenials(sink *contractDecisionSink) []policydecision.Record {
	var out []policydecision.Record
	for _, r := range sink.records {
		if r.Stage == "tool_event_reaction" && r.Outcome == policydecision.OutcomeDeny {
			out = append(out, r)
		}
	}
	return out
}

func driveBindingCall(ctx context.Context, t *testing.T, a *toolCallAssembler, id, name string, gate func(string, string, toolcall.SteerRequest) bool) (bool, error) {
	t.Helper()
	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: name},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, ToolName: name, Delta: `{"path":"x"}`},
	} {
		held, err := a.ingest(ctx, ev, toolcall.Meta{}, gate)
		if err != nil || !held {
			t.Fatalf("ingest %s: held=%v err=%v", ev.Kind, held, err)
		}
	}
	return a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: id}, toolcall.Meta{}, gate)
}

func TestToolCallAssembler_BindingRequiredSteerAcceptedWithholdsCall(t *testing.T) {
	gate := &bindingSteerGate{}
	a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		return bindingRequiredSteerResult(), nil
	}})
	held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
	if err != nil || !held {
		t.Fatalf("finish held=%v err=%v, want withheld success", held, err)
	}
	if gate.calls != 1 || gate.names[0] != "read" {
		t.Fatalf("gate calls=%d names=%v, want exactly one consultation for read", gate.calls, gate.names)
	}
	if req := gate.requests[0]; req.Instruction != bindingSteerInstruction || !req.Required {
		t.Fatalf("gate request = %+v, want the binding required steer", req)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("withheld call queued fragments: %v", got)
	}
	if _, receipt, ok := a.popCertifiedDrain(); ok || receipt != nil {
		t.Fatal("withheld call produced a certified (validated-release) drain entry")
	}
	if _, ok := a.omitted["call-a"]; !ok {
		t.Fatal("steer-withheld call was not recorded in the omitted set")
	}
	if a.denialPublished {
		t.Fatal("per-call steer publication consumed the attempt-wide terminal denial gate")
	}
	denials := bindingSteerDenials(sink)
	if len(denials) != 1 || denials[0].DecisionKey != "shield-rule" || denials[0].OutputCommitted ||
		denials[0].Effect != policydecision.EffectNone || denials[0].ReasonCode != "argument_denied" {
		t.Fatalf("denial records = %+v, want exactly one content-free shield-rule record", denials)
	}
	// Later lifecycle for the withheld identity fails closed, like omit.
	held, err = a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"}, toolcall.Meta{}, gate.admit)
	if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("after-withhold started held=%v err=%v, want policy denial", held, err)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("after-withhold lifecycle released %v", got)
	}
}

func TestToolCallAssembler_BindingRequiredSteerDeclinePathsDeny(t *testing.T) {
	accepting := func() *bindingSteerGate {
		return &bindingSteerGate{}
	}
	cases := map[string]struct {
		decide   func(toolcall.CompletedCall) (toolcall.Result, error)
		newGate  func() *bindingSteerGate
		wantGate int
	}{
		"gate declines": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				return bindingRequiredSteerResult(), nil
			},
			newGate: func() *bindingSteerGate {
				return &bindingSteerGate{accept: func(int) bool { return false }}
			},
			wantGate: 1,
		},
		"nil gate declines": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				return bindingRequiredSteerResult(), nil
			},
		},
		"unusable empty instruction": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				r := bindingRequiredSteerResult()
				r.Steer.Instruction = ""
				return r, nil
			},
			newGate: accepting,
		},
		"unusable turn budget": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				r := bindingRequiredSteerResult()
				r.Steer.TurnBudget = 4
				return r, nil
			},
			newGate: accepting,
		},
		"unusable rewrite name": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				r := bindingRequiredSteerResult()
				r.ToolName = "write"
				return r, nil
			},
			newGate: accepting,
		},
		"unusable rewrite args": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				r := bindingRequiredSteerResult()
				r.ArgsJSON = []byte(`{}`)
				return r, nil
			},
			newGate: accepting,
		},
		"finalizer error": {
			decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				return bindingRequiredSteerResult(), errors.New("boom")
			},
			newGate: accepting,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var gate func(string, string, toolcall.SteerRequest) bool
			var counter *bindingSteerGate
			if tc.newGate != nil {
				counter = tc.newGate()
				gate = counter.admit
			}
			a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: tc.decide})
			held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate)
			if !held || !aipapi.IsPolicyDenied(err) {
				t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
			}
			if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
				t.Errorf("denial = %v, want required_steer_denied", err)
			}
			if counter != nil && counter.calls != tc.wantGate {
				t.Errorf("gate calls = %d, want %d", counter.calls, tc.wantGate)
			}
			if got := omitDrain(t, a); len(got) != 0 {
				t.Fatalf("declined call queued fragments: %v", got)
			}
			if _, ok := a.omitted["call-a"]; ok {
				t.Fatal("declined call was recorded omitted")
			}
			if denials := bindingSteerDenials(sink); len(denials) != 1 || denials[0].DecisionKey != "shield-rule" {
				t.Fatalf("denial records = %+v, want exactly one shield-rule record", denials)
			}
		})
	}
}

func TestToolCallAssembler_BindingNonRequiredSteerUnchangedDenied(t *testing.T) {
	cases := map[string]toolcall.Result{
		"advisory steer":        {Action: toolcall.ActionSteer, Steer: &toolcall.SteerRequest{Instruction: bindingSteerInstruction, TurnBudget: 1}, Decision: omitEvidence()},
		"steer without request": {Action: toolcall.ActionSteer, Decision: omitEvidence()},
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			gate := &bindingSteerGate{}
			a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				return result, nil
			}})
			held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
			if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
			}
			if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "tool_validation_denied" {
				t.Errorf("denial = %v, want the pre-existing tool_validation_denied", err)
			}
			if gate.calls != 0 {
				t.Fatalf("gate calls = %d, want 0: a binding advisory steer must not spend steer budget", gate.calls)
			}
			if got := omitDrain(t, a); len(got) != 0 {
				t.Fatalf("denied call queued fragments: %v", got)
			}
			if denials := bindingSteerDenials(sink); len(denials) != 1 {
				t.Fatalf("denial records = %+v, want exactly one", denials)
			}
		})
	}
}

func TestToolCallAssembler_BindingRequiredSteerBudgetExhaustedDeniesSecondCall(t *testing.T) {
	// Production admission accepts one correction per attempt budget and
	// declines the next (already_withholding / budget_spent).
	gate := &bindingSteerGate{accept: func(call int) bool { return call == 1 }}
	a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		return bindingRequiredSteerResult(), nil
	}})
	held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
	if err != nil || !held {
		t.Fatalf("first finish held=%v err=%v, want withheld success", held, err)
	}
	held, err = driveBindingCall(ctx, t, a, "call-b", "read", gate.admit)
	if !held || !aipapi.IsPolicyDenied(err) {
		t.Fatalf("second finish held=%v err=%v, want policy denial once budget is spent", held, err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Errorf("second denial = %v, want required_steer_denied", err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls = %d, want 2 (one admission per call, no silent replay)", gate.calls)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("calls queued fragments: %v", got)
	}
	if _, ok := a.omitted["call-a"]; !ok {
		t.Fatal("first call was not recorded withheld")
	}
	if _, ok := a.omitted["call-b"]; ok {
		t.Fatal("budget-declined call was recorded withheld")
	}
	if denials := bindingSteerDenials(sink); len(denials) != 2 {
		t.Fatalf("denial records = %+v, want one per call", denials)
	}
}

func TestToolCallAssembler_BindingRequiredSteerAbsentCatalogCall(t *testing.T) {
	// Shield's unknown-tool denial: the call names a tool the catalog does
	// not contain, so the binding exemption must not require catalog presence.
	for _, accept := range []bool{true, false} {
		gate := &bindingSteerGate{accept: func(int) bool { return accept }}
		a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return bindingRequiredSteerResult(), nil
		}})
		held, err := driveBindingCall(ctx, t, a, "call-ghost", "ghost_tool", gate.admit)
		if accept {
			if err != nil || !held {
				t.Fatalf("absent-catalog finish held=%v err=%v, want withheld success", held, err)
			}
			if _, ok := a.omitted["call-ghost"]; !ok {
				t.Fatal("absent-catalog call was not recorded withheld")
			}
		} else {
			if !held || !aipapi.IsPolicyDenied(err) {
				t.Fatalf("absent-catalog decline held=%v err=%v, want policy denial", held, err)
			}
			if _, ok := a.omitted["call-ghost"]; ok {
				t.Fatal("declined absent-catalog call was recorded withheld")
			}
		}
		if got := omitDrain(t, a); len(got) != 0 {
			t.Fatalf("absent-catalog call queued fragments: %v", got)
		}
		if denials := bindingSteerDenials(sink); len(denials) != 1 {
			t.Fatalf("denial records = %+v, want exactly one", denials)
		}
	}
}

func TestToolCallAssembler_BindingRequiredSteerAfterAcceptedRequiredSteerDenied(t *testing.T) {
	gate := &bindingSteerGate{accept: func(call int) bool { return call == 1 }}
	early := bindingRequiredSteerResult()
	early.Decision = nil
	a, sink, ctx := newOmitBindingAssembler(t,
		omitStubFin{id: "early-required-steer", order: 0, decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return early, nil
		}},
		omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return bindingRequiredSteerResult(), nil
		}},
	)
	held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
	if !held || !aipapi.IsPolicyDenied(err) {
		t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Errorf("denial = %v, want required_steer_denied", err)
	}
	if gate.calls != 2 {
		t.Fatalf("gate calls = %d, want 2: the second required steer must be offered and declined", gate.calls)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("call queued fragments: %v", got)
	}
	if _, ok := a.omitted["call-a"]; ok {
		t.Fatal("call was recorded withheld after the binding steer was declined")
	}
	if denials := bindingSteerDenials(sink); len(denials) != 1 || denials[0].DecisionKey != "shield-rule" {
		t.Fatalf("denial records = %+v, want exactly one shield-rule record", denials)
	}
}

func TestToolCallAssembler_CancelDuringBindingSteerKeepsCause(t *testing.T) {
	var cancel context.CancelFunc
	gate := &bindingSteerGate{}
	a, sink, parent := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		cancel()
		return bindingRequiredSteerResult(), nil
	}})
	ctx, c := context.WithCancel(parent)
	cancel = c
	defer c()
	_, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if len(sink.records) != 0 {
		t.Fatalf("records=%v, want none on cancellation", sink.records)
	}
	if gate.calls != 0 {
		t.Fatalf("gate calls = %d, want 0 on cancellation", gate.calls)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("canceled call queued fragments: %v", got)
	}
}

// installBindingAssemblerForCorrection rebinds the TCC harness B1 attempt to
// a turn-context binding assembler, mirroring newOmitBindingAssembler: the
// stock harness assembler is built on a background context, which cannot
// enroll a binding finalizer.
func installBindingAssemblerForCorrection(t *testing.T, h *tccHarness, fin toolcall.Finalizer) {
	t.Helper()
	if h.stream.facts.recvViews.PolicyTurn == nil {
		h.stream.facts.recvViews.PolicyTurn = policydecision.NewTurn(policydecision.TurnFacts{})
	}
	ctx := h.stream.facts.projectContext(t.Context(), nil)
	a := newTurnToolCallAssembler(ctx, []toolcall.Finalizer{fin}, 65536, steerCatalog())
	if a == nil {
		t.Fatal("binding assembler is nil")
	}
	if a.binding == "" {
		t.Fatalf("binding assembler = %#v (initErr=%v)", a, a.initErr)
	}
	h.attempt.toolFinal = a
	h.attempt.toolValidation = a.validation
}

func bindingSteerTCCFin() toolcall.Finalizer {
	return omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
		if call.ToolCallID == "c1" {
			r := bindingRequiredSteerResult()
			r.ReasonCode = toolcall.ReasonUnknownToolName
			return r, nil
		}
		return tooltoolPass(), nil
	}}
}

func bindingSteerB1Script() []aipapi.Event {
	b1 := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	b1 = append(b1, twCallEvents("c1", correctionName, `{"q":"x"}`, 1)...)
	b1 = append(b1, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: tccB1LaterText})
	return append(b1, aipapi.Event{Kind: aipapi.EventResponseFinished})
}

func TestBindingRequiredSteer_HiddenContinuationRunsOnce(t *testing.T) {
	t.Parallel()
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(bindingSteerB1Script()), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Events = tccB2Script()

	events, err := tccDrain(t, h.stream)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("terminal recv error = %v, want io.EOF", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" {
			t.Fatalf("withheld call fragment reached the client: %v", ev.Kind)
		}
	}
	if strings.Contains(tccEventPayload(events), tccB1LaterText) {
		t.Fatal("B1 later text reached the client")
	}
	if names := tccDeliveredToolNames(events); !slices.Equal(names, []string{steerToolName}) {
		t.Fatalf("delivered tool calls = %v, want only B2's corrected call", names)
	}
	if h.opens.Load() != 1 {
		t.Fatalf("continuation opens = %d, want exactly 1", h.opens.Load())
	}
	if puts := h.writer.puts; len(puts) != 1 || puts[0].Message.Text != bindingSteerInstruction {
		t.Fatalf("correction overlay puts = %+v, want exactly one put carrying the steer instruction", puts)
	}
	if got := strings.Count(h.logs.String(), "outcome=corrected"); got != 1 {
		t.Fatalf("corrected outcomes = %d, want exactly 1: %q", got, h.logs.String())
	}
}

func TestBindingRequiredSteer_GateDeclineDeniesWithoutContinuation(t *testing.T) {
	t.Parallel()
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(bindingSteerB1Script()), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Events = tccB2Script()
	// No steering writer: the production gate declines admission, and a
	// required steer must deny rather than release or continue.
	h.stream.terminal.steeringWriterFactory = nil

	events, err := tccDrain(t, h.stream)
	if !aipapi.IsPolicyDenied(err) {
		t.Fatalf("terminal recv error = %v, want policy denial", err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Fatalf("denial = %v, want required_steer_denied", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" {
			t.Fatalf("declined call fragment reached the client: %v", ev.Kind)
		}
	}
	if h.opens.Load() != 0 {
		t.Fatalf("continuation opens = %d, want 0 on gate decline", h.opens.Load())
	}
	if got := strings.Count(h.logs.String(), "outcome=denied reason=required_steer_denied"); got != 1 {
		t.Fatalf("required-steer denial log records = %d, want exactly 1: %q", got, h.logs.String())
	}
}

func TestToolCallAssembler_BindingRequiredSteerWithholdsCallButReleasesSibling(t *testing.T) {
	gate := &bindingSteerGate{}
	a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
		if call.ToolCallID == "call-a" {
			return bindingRequiredSteerResult(), nil
		}
		return tooltoolPass(), nil
	}})
	if held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit); err != nil || !held {
		t.Fatalf("steered finish held=%v err=%v, want withheld success", held, err)
	}
	if held, err := driveBindingCall(ctx, t, a, "call-b", "read", gate.admit); err != nil || !held {
		t.Fatalf("sibling finish held=%v err=%v, want released success", held, err)
	}
	var released []aipapi.Event
	for {
		ev, receipt, ok := a.popCertifiedDrain()
		if !ok {
			break
		}
		if receipt == nil {
			t.Fatalf("sibling fragment %s carries no validated-release receipt", ev.Kind)
		}
		released = append(released, ev)
	}
	if got := omitStartedIDs(released); len(got) != 1 || got[0] != "call-b" {
		t.Fatalf("released started IDs = %v, want [call-b] only", got)
	}
	for _, ev := range released {
		if ev.ToolCallID == "call-a" {
			t.Fatalf("steer-withheld fragment released: %v", ev.Kind)
		}
	}
	if denials := bindingSteerDenials(sink); len(denials) != 1 {
		t.Fatalf("denial records = %+v, want exactly one for the withheld call", denials)
	}
}

func TestToolCallAssembler_BindingRequiredSteerSuppressesDeferredAdvisory(t *testing.T) {
	// Earlier non-binding advisories are deferred until the binding finalizer
	// approves the call. A binding required steer is not approval: its stronger
	// decision must be offered once and must not be starved by an advisory that
	// would consume the turn's single correction slot.
	gate := &bindingSteerGate{}
	a, sink, ctx := newOmitBindingAssembler(t,
		omitStubFin{id: "early-advisory-steer", order: 0, decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionSteer, Steer: &toolcall.SteerRequest{Instruction: "try an offered tool", TurnBudget: 1}}, nil
		}},
		omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return bindingRequiredSteerResult(), nil
		}},
	)
	held, err := driveBindingCall(ctx, t, a, "call-a", "read", gate.admit)
	if !held || err != nil {
		t.Fatalf("finish held=%v err=%v, want withheld success", held, err)
	}
	if gate.calls != 1 || len(gate.names) != 1 || gate.names[0] != "read" {
		t.Fatalf("gate calls=%d names=%v, want exactly one consultation for read", gate.calls, gate.names)
	}
	if req := gate.requests[0]; req.Instruction != bindingSteerInstruction || !req.Required {
		t.Fatalf("gate request = %+v, want the binding required steer, not the deferred advisory", req)
	}
	if got := omitDrain(t, a); len(got) != 0 {
		t.Fatalf("call queued fragments: %v", got)
	}
	if _, ok := a.omitted["call-a"]; !ok {
		t.Fatal("binding-steered call was not recorded withheld")
	}
	if denials := bindingSteerDenials(sink); len(denials) != 1 || denials[0].DecisionKey != "shield-rule" {
		t.Fatalf("denial records = %+v, want exactly one shield-rule record", denials)
	}
}

func bindingSteerEveryCallFin() toolcall.Finalizer {
	return omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		r := bindingRequiredSteerResult()
		r.ReasonCode = toolcall.ReasonUnknownToolName
		return r, nil
	}}
}

func TestBindingRequiredSteer_WithheldCallOnlyFinishContinues(t *testing.T) {
	t.Parallel()
	b1 := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	b1 = append(b1, twCallEvents("c1", correctionName, `{"q":"x"}`, 1)...)
	b1 = append(b1, aipapi.Event{Kind: aipapi.EventResponseFinished})
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(b1), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Events = tccB2Script()

	events, err := tccDrain(t, h.stream)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("terminal recv error = %v, want io.EOF", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" {
			t.Fatalf("withheld call fragment reached the client: %v", ev.Kind)
		}
	}
	if names := tccDeliveredToolNames(events); !slices.Equal(names, []string{steerToolName}) {
		t.Fatalf("delivered tool calls = %v, want only B2's corrected call", names)
	}
	if h.opens.Load() != 1 {
		t.Fatalf("continuation opens = %d, want exactly 1", h.opens.Load())
	}
}

func TestBindingRequiredSteer_OverlayWriteFailureDeniesWithoutContinuation(t *testing.T) {
	t.Parallel()
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(bindingSteerB1Script()), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Events = tccB2Script()
	h.writer.putErr = errors.New("steering persistence unavailable")

	events, err := tccDrain(t, h.stream)
	if !aipapi.IsPolicyDenied(err) {
		t.Fatalf("terminal recv error = %v, want policy denial", err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Fatalf("denial = %v, want required_steer_denied", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" {
			t.Fatalf("denied call fragment reached the client: %v", ev.Kind)
		}
	}
	if strings.Contains(tccEventPayload(events), tccB1LaterText) {
		t.Fatal("B1 later text reached the client on overlay write failure")
	}
	if h.opens.Load() != 0 {
		t.Fatalf("continuation opens = %d, want 0 on overlay write failure", h.opens.Load())
	}
	if !h.writer.deactivatedOverlay(toolNameCorrectionOverlayID) {
		t.Fatal("failed overlay write left the correction overlay active")
	}
	if got := strings.Count(h.logs.String(), "outcome=denied reason=required_steer_denied"); got != 1 {
		t.Fatalf("required-steer denial log records = %d, want exactly 1: %q", got, h.logs.String())
	}
}

func TestBindingRequiredSteer_RepeatedOnCorrectedAttemptDeniesOnce(t *testing.T) {
	t.Parallel()
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(bindingSteerB1Script()), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Finalizers = []toolcall.Finalizer{bindingSteerEveryCallFin()}
	b2 := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
	b2 = append(b2, twCallEvents("c2", correctionName, `{"q":"y"}`, 1)...)
	h.b2Events = append(b2, aipapi.Event{Kind: aipapi.EventResponseFinished})

	events, err := tccDrain(t, h.stream)
	if !aipapi.IsPolicyDenied(err) {
		t.Fatalf("terminal recv error = %v, want policy denial", err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Fatalf("denial = %v, want required_steer_denied", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" || ev.ToolCallID == "c2" {
			t.Fatalf("repeated denied call fragment reached the client: %v %s", ev.Kind, ev.ToolCallID)
		}
	}
	if h.opens.Load() != 1 {
		t.Fatalf("continuation opens = %d, want exactly 1: B2's repeated required steer must deny, not open B3", h.opens.Load())
	}
}

func TestBindingRequiredSteer_ReasoningDeclineDeniesWithoutContinuation(t *testing.T) {
	t.Parallel()
	// The binding steer leaves AllowAfterReasoning false, so reasoning
	// already produced on this attempt makes the production gate decline;
	// a required steer must then deny, never release the call.
	b1 := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "the requested tool does not exist"},
	}
	b1 = append(b1, twCallEvents("c1", correctionName, `{"q":"x"}`, 1)...)
	b1 = append(b1, aipapi.Event{Kind: aipapi.EventResponseFinished})
	h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(b1), bindingSteerTCCFin())
	installBindingAssemblerForCorrection(t, h, bindingSteerTCCFin())
	h.b2Events = tccB2Script()

	events, err := tccDrain(t, h.stream)
	if !aipapi.IsPolicyDenied(err) {
		t.Fatalf("terminal recv error = %v, want policy denial", err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Fatalf("denial = %v, want required_steer_denied", err)
	}
	for _, ev := range events {
		if ev.ToolCallID == "c1" {
			t.Fatalf("declined call fragment reached the client: %v", ev.Kind)
		}
	}
	if h.opens.Load() != 0 {
		t.Fatalf("continuation opens = %d, want 0 on reasoning decline", h.opens.Load())
	}
}
