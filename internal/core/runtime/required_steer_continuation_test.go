package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

type requiredColorFinalizer struct{}

func (requiredColorFinalizer) ID() string { return "required-color" }
func (requiredColorFinalizer) Order() int { return 50 }
func (requiredColorFinalizer) Finalize(_ context.Context, call toolcall.CompletedCall, _ aipapi.ToolDef, _ []aipapi.ToolDef, _ toolcall.Meta) (toolcall.Result, error) {
	if call.ToolCallID == "c1" {
		r := requiredSteerResult()
		r.Steer.AllowAfterReasoning = true
		return r, nil
	}
	return steerPassResult(), nil
}

func TestRequiredSteerReplacement(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "published", true: "refused"}[fail], func(t *testing.T) {
			h := newTCCHarnessWithFinalizers(t, &withholdErrStream{events: tccB1Script(), err: io.EOF}, requiredColorFinalizer{}, &steerFin{id: "advisory", order: 100, result: steerResult()})
			h.b2Events = tccB2Script()
			var outcomes []aipapi.AttemptOutcome
			h.attempt.recordAttemptLoggedFn = func(_ context.Context, p recordAttemptParams, _ diag.AttrOpts) {
				outcomes = append(outcomes, p.Outcome)
			}
			if fail {
				h.openErr = errors.New("offline admission refusal")
			}
			events, err := tccDrain(t, h.stream)
			if fail {
				if !aipapi.IsPolicyDenied(err) {
					t.Fatalf("error=%v", err)
				}
			} else if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			for _, ev := range events {
				if ev.ToolCallID == "c1" {
					t.Fatalf("denied lifecycle released: %v", ev)
				}
			}
			if logs := h.logs.String(); strings.Contains(logs, "outcome=delivered") ||
				!strings.Contains(logs, "outcome=withheld reason=already_withholding") {
				t.Fatalf("required steering diagnostics falsely report delivery or omit the withheld decline: %s", logs)
			}
			if fail && (len(outcomes) != 1 || outcomes[0] != aipapi.AttemptSurfacedFailure) {
				t.Fatalf("denial attempt outcomes = %v, want one surfaced failure", outcomes)
			}
			if h.opens.Load() != 1 {
				t.Fatalf("opens=%d", h.opens.Load())
			}
			if !fail && len(tccDeliveredToolNames(events)) != 1 {
				t.Fatal("replacement's independently passed call missing")
			}
		})
	}
}

func TestToolCorrectionPublicationCancellationKeepsClaimPath(t *testing.T) {
	for _, required := range []bool{false, true} {
		name := "advisory"
		finalizer := tccSteerFin()
		if required {
			name = "required"
			finalizer = requiredColorFinalizer{}
		}
		t.Run(name, func(t *testing.T) {
			for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
				t.Run(cause.Error(), func(t *testing.T) {
					h := newTCCHarnessWithFinalizers(t, aipapi.NewFixedEventStream(tccB1Script()), finalizer)
					h.openErr = cause
					var outcomes []aipapi.AttemptOutcome
					h.attempt.recordAttemptLoggedFn = func(_ context.Context, p recordAttemptParams, _ diag.AttrOpts) {
						outcomes = append(outcomes, p.Outcome)
					}

					events, err := tccDrain(t, h.stream)
					if !errors.Is(err, cause) || h.opens.Load() != 1 {
						t.Fatalf("correction publication: err=%v opens=%d, want %v and one open", err, h.opens.Load(), cause)
					}
					for _, ev := range events {
						if ev.ToolCallID == "c1" || ev.Kind == aipapi.EventResponseFinished {
							t.Fatalf("canceled correction released private output: %v", ev)
						}
					}
					for _, outcome := range outcomes {
						if outcome != aipapi.AttemptCancelled {
							t.Fatalf("cancellation recorded as %v, want cancellation only", outcomes)
						}
					}
					if !h.stream.terminal.finished() {
						t.Fatal("cancellation left the request unfinished")
					}
				})
			}
		})
	}
}
