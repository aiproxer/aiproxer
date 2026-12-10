package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

type bindingContractFinalizer struct{ enrolled bool }

func (f bindingContractFinalizer) ID() string { return "binding-contract" }
func (f bindingContractFinalizer) Order() int { return 10000 }
func (f bindingContractFinalizer) ToolCallValidation(context.Context) (bool, error) {
	return f.enrolled, nil
}

func (f bindingContractFinalizer) ToolCallBufferingRequirement() toolcall.BufferingSpec {
	return toolcall.BufferingSpec{MaxArgsBytes: 65536, Overflow: toolcall.OverflowReject}
}

func (f bindingContractFinalizer) Finalize(context.Context, toolcall.CompletedCall, aipapi.ToolDef, []aipapi.ToolDef, toolcall.Meta) (toolcall.Result, error) {
	return toolcall.Result{Action: toolcall.ActionPass}, nil
}

func TestBindingAssembly_InvalidLifecyclesReleaseNothing(t *testing.T) {
	start := aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call", ToolName: "read"}
	delta := aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call", Delta: `{}`}
	finish := aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call"}
	malformed := delta
	malformed.Delta = `{`
	renamed := finish
	renamed.ToolName = "other"
	freeform := start
	freeform.CustomTool = true
	undeclared := start
	undeclared.ToolName = "undeclared"
	blank := start
	blank.ToolCallID = ""
	cases := map[string][]aipapi.Event{
		"malformed":    {start, malformed, finish},
		"freeform":     {freeform, delta, finish},
		"undeclared":   {undeclared, delta, finish},
		"missing-id":   {blank, delta, finish},
		"orphan":       {delta, finish},
		"duplicate":    {start, start, delta, finish},
		"changed-name": {start, delta, renamed},
		"incomplete":   {start, delta, {Kind: aipapi.EventResponseFinished}},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			a := newTurnToolCallAssembler(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), []toolcall.Finalizer{bindingContractFinalizer{true}}, 65536, []aipapi.ToolDef{{Name: "read"}})
			denied := false
			for _, ev := range events {
				held, err := a.ingest(t.Context(), ev, toolcall.Meta{}, nil)
				if err != nil {
					if !errors.Is(err, aipapi.ErrPolicyDenied) {
						t.Fatalf("wrong denial class: %v", err)
					}
					denied = true
					break
				}
				if !held && ev.Kind != aipapi.EventResponseFinished {
					t.Fatalf("unvalidated fragment passed through: %s", ev.Kind)
				}
			}
			if !denied {
				t.Fatal("binding lifecycle accepted without policy denial")
			}
			if ev, ok := a.popDrain(); ok {
				t.Fatalf("denied call queued a fragment: %s", ev.Kind)
			}
		})
	}
}

func TestToolCallAssembler_OrdinaryIngestDoesNotInventCancellationFailure(t *testing.T) {
	t.Parallel()
	fin := newScopedFin(t, "budget", 0, toolcall.BufferingSpec{MaxArgsBytes: toolcall.MaxMandatoryMaxArgsBytes, Overflow: toolcall.OverflowReject}, mandatoryToolName)
	a := newToolCallAssembler([]toolcall.Finalizer{fin}, 0, mandatoryCatalog())
	if a == nil || a.binding != "" {
		t.Fatalf("ordinary assembler=%#v", a)
	}
	delta := strings.Repeat("x", toolcall.MaxMandatoryMaxArgsBytes)
	for _, id := range []string{"call-a", "call-b"} {
		if _, err := a.ingest(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: mandatoryToolName}, toolcall.Meta{}, nil); err != nil {
			t.Fatalf("%s started: %v", id, err)
		}
		if _, err := a.ingest(t.Context(), aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: delta}, toolcall.Meta{}, nil); err != nil {
			t.Fatalf("%s delta: %v", id, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if held, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "text"}, toolcall.Meta{}, nil); held || err != nil {
		t.Fatalf("ordinary pass-through became an assembly failure on cancellation: held=%v err=%v", held, err)
	}
	if _, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "over-budget", ToolName: mandatoryToolName}, toolcall.Meta{}, nil); err != nil {
		t.Fatalf("over-budget started: %v", err)
	}
	if _, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "over-budget", Delta: delta}, toolcall.Meta{}, nil); !errors.Is(err, ErrToolCallBufferBudget) {
		t.Fatalf("ordinary budget refusal became %v", err)
	}
}

func TestToolCallAssembler_BindingCancellationKeepsCancellationCause(t *testing.T) {
	t.Parallel()
	t.Run("enrolled binding", func(t *testing.T) {
		a := newSelectedToolCallAssembler(context.Background(), []toolcall.Finalizer{mutFin{}}, 1024, []aipapi.ToolDef{{Name: "t"}}, "binding")
		if a == nil || a.binding == "" {
			t.Fatalf("binding assembler=%#v", a)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "text"}, toolcall.Meta{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("binding cancellation lost its cause: %v", err)
		}
	})
	t.Run("failed enrollment", func(t *testing.T) {
		a := newTurnToolCallAssembler(context.Background(), []toolcall.Finalizer{failValidationFin{}}, 1024, []aipapi.ToolDef{{Name: "t"}})
		if a == nil || a.initErr == nil {
			t.Fatalf("failed enrollment assembler=%#v", a)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := a.ingest(ctx, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "text"}, toolcall.Meta{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("enrollment cancellation lost its cause: %v", err)
		}
	})
}

type failValidationFin struct{}

func (failValidationFin) ID() string { return "fail-validation" }
func (failValidationFin) Order() int { return 0 }
func (failValidationFin) ToolCallValidation(context.Context) (bool, error) {
	return false, errors.New("enrollment failed")
}

func (failValidationFin) ToolCallBufferingRequirement() toolcall.BufferingSpec {
	return toolcall.BufferingSpec{MaxArgsBytes: 65536, Overflow: toolcall.OverflowReject}
}

func (failValidationFin) Finalize(context.Context, toolcall.CompletedCall, aipapi.ToolDef, []aipapi.ToolDef, toolcall.Meta) (toolcall.Result, error) {
	return toolcall.Result{Action: toolcall.ActionPass}, nil
}
