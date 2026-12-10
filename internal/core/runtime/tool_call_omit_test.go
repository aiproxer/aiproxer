package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

type omitBindingFin struct {
	decide func(toolcall.CompletedCall) (toolcall.Result, error)
}

func (f omitBindingFin) ID() string { return "omit-binding" }
func (f omitBindingFin) Order() int { return 10000 }
func (f omitBindingFin) ToolCallValidation(context.Context) (bool, error) {
	return true, nil
}

func (f omitBindingFin) ToolCallBufferingRequirement() toolcall.BufferingSpec {
	return toolcall.BufferingSpec{MaxArgsBytes: 65536, Overflow: toolcall.OverflowReject}
}

func (f omitBindingFin) Finalize(_ context.Context, call toolcall.CompletedCall, _ aipapi.ToolDef, _ []aipapi.ToolDef, _ toolcall.Meta) (toolcall.Result, error) {
	if f.decide != nil {
		return f.decide(call)
	}
	return toolcall.Result{Action: toolcall.ActionPass, ReasonCode: toolcall.ReasonValidPassThrough}, nil
}

type omitStubFin struct {
	id     string
	order  int
	decide func(toolcall.CompletedCall) (toolcall.Result, error)
}

func (f omitStubFin) ID() string { return f.id }
func (f omitStubFin) Order() int { return f.order }
func (f omitStubFin) Finalize(_ context.Context, call toolcall.CompletedCall, _ aipapi.ToolDef, _ []aipapi.ToolDef, _ toolcall.Meta) (toolcall.Result, error) {
	return f.decide(call)
}

func omitEvidence() *toolcall.ValidationEvidence {
	return &toolcall.ValidationEvidence{ReasonCode: "argument_denied", RuleID: "shield-rule"}
}

func newOmitBindingAssembler(t *testing.T, fins ...toolcall.Finalizer) (*toolCallAssembler, *contractDecisionSink, context.Context) {
	t.Helper()
	sink := &contractDecisionSink{}
	ctx := extensions.WithDecisionEvidence(
		policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})),
		&extensions.DecisionEvidence{Emitter: extensions.NewEvidenceEmitter(sink, nil, false)},
	)
	a := newTurnToolCallAssembler(ctx, fins, 65536, []aipapi.ToolDef{{Name: "read"}, {Name: "write"}})
	if a == nil || a.binding == "" {
		t.Fatalf("binding assembler = %#v", a)
	}
	return a, sink, ctx
}

func ingestOmitEvent(ctx context.Context, t *testing.T, a *toolCallAssembler, ev aipapi.Event) {
	t.Helper()
	held, err := a.ingest(ctx, ev, toolcall.Meta{}, nil)
	if err != nil {
		t.Fatalf("ingest %s %s: %v", ev.Kind, ev.ToolCallID, err)
	}
	if !held {
		t.Fatalf("ingest %s %s was not held", ev.Kind, ev.ToolCallID)
	}
}

func omitDrain(t *testing.T, a *toolCallAssembler) []aipapi.Event {
	t.Helper()
	var out []aipapi.Event
	for {
		ev, ok := a.popDrain()
		if !ok {
			return out
		}
		out = append(out, ev)
	}
}

func omitStartedIDs(events []aipapi.Event) []string {
	var ids []string
	for _, ev := range events {
		if ev.Kind == aipapi.EventToolCallStarted {
			ids = append(ids, ev.ToolCallID)
		}
	}
	return ids
}

func TestToolCallAssembler_OmitDiscardsCallAtAnyPosition(t *testing.T) {
	for _, omitID := range []string{"call-a", "call-b", "call-c"} {
		t.Run(omitID, func(t *testing.T) {
			a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
				if call.ToolCallID == omitID {
					return toolcall.Result{Action: toolcall.ActionOmit, ReasonCode: "argument_denied", Decision: omitEvidence()}, nil
				}
				return toolcall.Result{Action: toolcall.ActionPass, ReasonCode: toolcall.ReasonValidPassThrough}, nil
			}})
			ids := []string{"call-a", "call-b", "call-c"}
			for _, id := range ids {
				ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: "read"})
			}
			for _, id := range ids {
				ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: `{"path":"x"}`})
			}
			for _, id := range ids {
				ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: id})
			}
			var want []string
			for _, id := range ids {
				if id != omitID {
					want = append(want, id)
				}
			}
			got := omitStartedIDs(omitDrain(t, a))
			if len(got) != len(want) {
				t.Fatalf("released started IDs = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("released started IDs = %v, want %v", got, want)
				}
			}
			if a.hasActiveCalls() {
				t.Fatal("omitted or released call still counts as active")
			}
			if err := a.popDrainError(); err != nil {
				t.Fatalf("omission set drain error: %v", err)
			}
			denials := 0
			for _, r := range sink.records {
				if r.Stage == "tool_event_reaction" && r.Outcome == policydecision.OutcomeDeny {
					denials++
					if r.DecisionKey != "shield-rule" || r.OutputCommitted {
						t.Fatalf("omission record = %+v", r)
					}
				}
			}
			if denials != 1 {
				t.Fatalf("denial records = %d, want exactly 1 (%+v)", denials, sink.records)
			}
			if _, ok := a.omitted[omitID]; !ok {
				t.Fatalf("omitted identity not recorded for %s", omitID)
			}
		})
	}
}

func TestToolCallAssembler_OmitPublishesOncePerCall(t *testing.T) {
	a, sink, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
		if call.ToolCallID != "call-c" {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}
		return toolcall.Result{Action: toolcall.ActionPass}, nil
	}})
	for _, id := range []string{"call-a", "call-b"} {
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: "read"})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: `{}`})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: id})
		if ev, ok := a.popDrain(); ok {
			t.Fatalf("omitted call queued a fragment: %s", ev.Kind)
		}
		if _, receipt, ok := a.popCertifiedDrain(); ok || receipt != nil {
			t.Fatal("omitted call produced a certified drain entry")
		}
	}
	if a.denialPublished {
		t.Fatal("omission consumed the attempt-wide terminal denial gate")
	}
	denials := 0
	for _, r := range sink.records {
		if r.Stage == "tool_event_reaction" && r.Outcome == policydecision.OutcomeDeny {
			denials++
		}
	}
	if denials != 2 {
		t.Fatalf("denial records = %d, want 2 (%+v)", denials, sink.records)
	}
}

func TestToolCallAssembler_OmitMalformedBindingResultIsDenied(t *testing.T) {
	validSteer := &toolcall.SteerRequest{Instruction: "call an offered tool", TurnBudget: 1}
	cases := map[string]func(toolcall.CompletedCall) (toolcall.Result, error){
		"steer-payload": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, Steer: validSteer, Decision: omitEvidence()}, nil
		},
		"tool-name": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, ToolName: "read", Decision: omitEvidence()}, nil
		},
		"args": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, ArgsJSON: []byte(`{}`), Decision: omitEvidence()}, nil
		},
		"with-error": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, errors.New("boom")
		},
		"binding-reject": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionReject, ReasonCode: "no"}, nil
		},
		"binding-steer": func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionSteer, Steer: validSteer}, nil
		},
	}
	for name, decide := range cases {
		t.Run(name, func(t *testing.T) {
			a, _, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: decide})
			ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
			ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`})
			held, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"}, toolcall.Meta{}, nil)
			if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
			}
			if ev, ok := a.popDrain(); ok {
				t.Fatalf("denied call queued a fragment: %s", ev.Kind)
			}
		})
	}
}

func TestToolCallAssembler_OmitFromNonLastFinalizerIsDenied(t *testing.T) {
	a, _, ctx := newOmitBindingAssembler(t,
		omitStubFin{id: "early-omit", order: 0, decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}},
		omitBindingFin{},
	)
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`})
	held, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"}, toolcall.Meta{}, nil)
	if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
	}
	if ev, ok := a.popDrain(); ok {
		t.Fatalf("denied call queued a fragment: %s", ev.Kind)
	}
}

func TestToolCallAssembler_OmitWithoutBindingIsDenied(t *testing.T) {
	a := newToolCallAssembler([]toolcall.Finalizer{omitStubFin{id: "plain-omit", order: 0, decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
	}}}, 65536, []aipapi.ToolDef{{Name: "read"}})
	if a == nil {
		t.Fatal("assembler")
	}
	ctx := t.Context()
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`})
	held, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"}, toolcall.Meta{}, nil)
	if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
		t.Fatalf("finish held=%v err=%v, want policy denial", held, err)
	}
	if ev, ok := a.popDrain(); ok {
		t.Fatalf("unsupported omission queued a fragment: %s", ev.Kind)
	}
}

func TestToolCallAssembler_OmitLegacyNonBindingDispositionsUnchanged(t *testing.T) {
	catalog := []aipapi.ToolDef{{Name: "read"}, {Name: "write"}}
	run := func(t *testing.T, fin toolcall.Finalizer) (*toolCallAssembler, context.Context) {
		t.Helper()
		a := newToolCallAssembler([]toolcall.Finalizer{fin}, 65536, catalog)
		if a == nil {
			t.Fatal("assembler")
		}
		ctx := t.Context()
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{"path":"x"}`})
		return a, ctx
	}
	finish := aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"}

	t.Run("pass", func(t *testing.T) {
		a, ctx := run(t, omitStubFin{id: "pass", decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionPass}, nil
		}})
		if _, err := a.ingest(ctx, finish, toolcall.Meta{}, nil); err != nil {
			t.Fatal(err)
		}
		if got := omitStartedIDs(omitDrain(t, a)); len(got) != 1 || got[0] != "call-a" {
			t.Fatalf("pass released %v", got)
		}
	})
	t.Run("rewrite", func(t *testing.T) {
		a, ctx := run(t, omitStubFin{id: "rewrite", decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionRewrite, ToolName: "write", ArgsJSON: []byte(`{"path":"y"}`)}, nil
		}})
		if _, err := a.ingest(ctx, finish, toolcall.Meta{}, nil); err != nil {
			t.Fatal(err)
		}
		events := omitDrain(t, a)
		if len(events) != 3 || events[0].ToolName != "write" {
			t.Fatalf("rewrite released %#v", events)
		}
	})
	t.Run("reject", func(t *testing.T) {
		a, ctx := run(t, omitStubFin{id: "reject", decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionReject, ReasonCode: "no"}, nil
		}})
		_, err := a.ingest(ctx, finish, toolcall.Meta{}, nil)
		var reject *toolcall.RejectError
		if !errors.As(err, &reject) {
			t.Fatalf("reject err = %v, want RejectError", err)
		}
		if ev, ok := a.popDrain(); ok {
			t.Fatalf("rejected call queued a fragment: %s", ev.Kind)
		}
	})
}

func TestToolCallAssembler_OmitAfterAcceptedRequiredSteerDenied(t *testing.T) {
	validSteer := &toolcall.SteerRequest{Instruction: "call an offered tool", TurnBudget: 1, Required: true}
	a, sink, ctx := newOmitBindingAssembler(t,
		omitStubFin{id: "early-required-steer", order: 0, decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionSteer, Steer: validSteer}, nil
		}},
		omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
		}},
	)
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
	ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`})
	gate := func(name, triggerReason string, req toolcall.SteerRequest) bool { return true }
	held, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"}, toolcall.Meta{}, gate)
	if !held || !aipapi.IsPolicyDenied(err) {
		t.Fatalf("omit after accepted required steer held=%v err=%v, want policy denial (required correction must never be silently dropped)", held, err)
	}
	if d := aipapi.PolicyDecisionErrorFrom(err); d == nil || d.ReasonCode != "required_steer_denied" {
		t.Errorf("required steer denial = %v", err)
	}
	for _, r := range sink.records {
		if r.DecisionKey == "shield-rule" {
			t.Errorf("omission evidence published on refusal: %+v", r)
		}
	}
	if _, omitted := a.omitted["call-a"]; omitted {
		t.Fatal("call was recorded omitted after its required steer was accepted")
	}
}

func TestToolCallAssembler_CancelDuringOmitKeepsCause(t *testing.T) {
	var cancel context.CancelFunc
	a, sink, parent := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
		cancel()
		return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
	}})
	ctx, c := context.WithCancel(parent)
	cancel = c
	defer c()
	ev := omitTerminalToolLifecycle("test")
	for _, e := range ev[:2] {
		ingestOmitEvent(ctx, t, a, e)
	}
	_, err := a.ingest(ctx, ev[2], toolcall.Meta{}, nil)
	if !errors.Is(err, context.Canceled) || len(sink.records) != 0 {
		t.Fatalf("err=%v records=%v", err, sink.records)
	}
}

func TestToolCallAssembler_OmitDoesNotSpendAdvisoryBudget(t *testing.T) {
	for _, required := range []bool{false, true} {
		a, _, ctx := newOmitBindingAssembler(t, omitStubFin{id: "steer", decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
			return toolcall.Result{Action: toolcall.ActionSteer, Steer: &toolcall.SteerRequest{Instruction: "use an offered tool", TurnBudget: 1, Required: required && call.ToolCallID == "second"}}, nil
		}}, omitBindingFin{decide: func(call toolcall.CompletedCall) (toolcall.Result, error) {
			if call.ToolCallID == "first" {
				return toolcall.Result{Action: toolcall.ActionOmit}, nil
			}
			return tooltoolPass(), nil
		}})
		var admissions []string
		for _, id := range []string{"first", "second"} {
			for _, ev := range omitTerminalToolLifecycle(id) {
				_, err := a.ingest(ctx, ev, toolcall.Meta{}, func(string, string, toolcall.SteerRequest) bool {
					admissions = append(admissions, id)
					return len(admissions) == 1
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if len(admissions) != 1 || admissions[0] != "second" {
			t.Fatalf("required=%v: steer admissions=%v", required, admissions)
		}
	}
}

func TestToolCallAssembler_OmitAbsentCatalogCall(t *testing.T) {
	// The catalog in newOmitBindingAssembler is {read, write}; a backend
	// proposal naming ghost_tool is absent from it. The binding finalizer
	// must still be consulted: its ActionOmit discards the call, while any
	// other disposition (here Pass) remains a fail-closed refusal and
	// releases nothing.
	run := func(t *testing.T, decide func(toolcall.CompletedCall) (toolcall.Result, error)) (*toolCallAssembler, context.Context) {
		t.Helper()
		a, _, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: decide})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-ghost", ToolName: "ghost_tool"})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-ghost", ToolName: "ghost_tool", Delta: `{}`})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-kept", ToolName: "read"})
		ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-kept", Delta: `{}`})
		return a, ctx
	}
	finish := func(t *testing.T, a *toolCallAssembler, ctx context.Context, id string) error {
		t.Helper()
		_, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: id}, toolcall.Meta{}, nil)
		return err
	}

	t.Run("binding omit discards absent-catalog call and keeps sibling", func(t *testing.T) {
		a, ctx := run(t, func(call toolcall.CompletedCall) (toolcall.Result, error) {
			if call.ToolCallID == "call-ghost" {
				return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
			}
			return tooltoolPass(), nil
		})
		if err := finish(t, a, ctx, "call-ghost"); err != nil {
			t.Fatalf("absent-catalog omit finish: %v", err)
		}
		if _, ok := a.omitted["call-ghost"]; !ok {
			t.Fatal("absent-catalog call was not recorded omitted")
		}
		if err := finish(t, a, ctx, "call-kept"); err != nil {
			t.Fatalf("sibling finish: %v", err)
		}
		if got := omitStartedIDs(omitDrain(t, a)); len(got) != 1 || got[0] != "call-kept" {
			t.Fatalf("released started IDs=%v, want [call-kept]", got)
		}
	})

	t.Run("binding pass for absent-catalog call still refuses", func(t *testing.T) {
		a, ctx := run(t, func(toolcall.CompletedCall) (toolcall.Result, error) {
			return tooltoolPass(), nil
		})
		err := finish(t, a, ctx, "call-ghost")
		if !errors.Is(err, aipapi.ErrPolicyDenied) {
			t.Fatalf("absent-catalog pass err=%v, want policy denial", err)
		}
		if out := omitDrain(t, a); len(out) != 0 {
			t.Fatalf("absent-catalog pass released %v", out)
		}
	})
}

func TestToolCallAssembler_OmitAfterOmitLifecycleFailsClosed(t *testing.T) {
	cases := map[string]aipapi.Event{
		"started-again":  {Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"},
		"delta-after":    {Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`},
		"finished-again": {Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			a, _, ctx := newOmitBindingAssembler(t, omitBindingFin{decide: func(toolcall.CompletedCall) (toolcall.Result, error) {
				return toolcall.Result{Action: toolcall.ActionOmit, Decision: omitEvidence()}, nil
			}})
			ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-a", ToolName: "read"})
			ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-a", Delta: `{}`})
			ingestOmitEvent(ctx, t, a, aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-a"})
			held, err := a.ingest(ctx, ev, toolcall.Meta{}, nil)
			if !held || !errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatalf("after-omit %s held=%v err=%v, want policy denial", ev.Kind, held, err)
			}
			if out := omitDrain(t, a); len(out) != 0 {
				t.Fatalf("after-omit %s released %v", ev.Kind, out)
			}
		})
	}
}
