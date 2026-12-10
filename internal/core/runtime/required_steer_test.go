package runtime

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

func requiredSteerResult() toolcall.Result {
	r := steerResult()
	r.Steer.Required = true
	return r
}

func TestRequiredSteerAssembler(t *testing.T) {
	for _, mode := range []string{"absent", "declined", "accepted", "malformed", "wrong_action"} {
		t.Run(mode, func(t *testing.T) {
			r := requiredSteerResult()
			var gate func(string, string, toolcall.SteerRequest) bool
			if mode != "absent" {
				gate = func(string, string, toolcall.SteerRequest) bool { return mode == "accepted" }
			}
			if mode == "malformed" {
				r.Steer.Instruction = ""
			}
			if mode == "wrong_action" {
				r.Action = toolcall.ActionPass
			}
			tail := &steerFin{id: "tail", order: 100, result: steerPassResult()}
			a := newToolCallAssembler([]toolcall.Finalizer{&steerFin{id: "required", order: 50, result: r}, tail}, 0, steerCatalog())
			events, _, err := steerDriveCall(t, a, "c1", steerToolName, gate)
			if mode == "accepted" {
				if err != nil || tail.calls != 1 {
					t.Fatalf("accepted: %v tail=%d", err, tail.calls)
				}
			} else if !aipapi.IsPolicyDenied(err) || len(events) != 0 || tail.calls != 0 {
				t.Fatalf("denial: err=%v events=%v tail=%d", err, events, tail.calls)
			}
		})
	}
}

func TestRequiredSteerNeverReplays(t *testing.T) {
	for _, mode := range []string{"prior_text", "eof", "backend_error", "finish", "overflow", "later_error", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			prefix := []aipapi.Event{{Kind: aipapi.EventResponseStarted}}
			if mode == "prior_text" {
				prefix = append(prefix, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "earlier"})
			}
			prefix = append(prefix, twCallEvents("c1", correctionName, `{"color":"blue"}`, 1)...)
			if mode == "finish" {
				prefix = append(prefix, aipapi.Event{Kind: aipapi.EventResponseFinished})
			}
			if mode == "overflow" {
				for range maxWithheldEvents + 1 {
					prefix = append(prefix, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "later"})
				}
			}
			if mode == "later_error" {
				prefix = append(prefix, aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "incomplete", ToolName: steerToolName}, aipapi.Event{Kind: aipapi.EventResponseFinished})
			}
			if mode == "eof" || mode == "backend_error" {
				prefix = append(prefix, aipapi.Event{Kind: aipapi.EventUsageDelta, OutputTokens: 7})
			}
			end := error(io.EOF)
			if mode == "backend_error" {
				end = errors.New("offline backend failure")
			}
			if mode == "canceled" {
				end = context.Canceled
			}
			h := newTWHarness(t, &withholdErrStream{events: prefix, err: end}, &steerFin{id: "required", order: 50, result: requiredSteerResult()})
			events, err := drainWithholdErrStream(t, h.stream)
			if mode == "canceled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation lost: %v", err)
				}
			} else if !aipapi.IsPolicyDenied(err) {
				t.Fatalf("error=%v events=%v", err, events)
			}
			for _, ev := range events {
				if ev.ToolCallID == "c1" || ev.Kind == aipapi.EventUsageDelta || ev.Kind == aipapi.EventResponseFinished {
					t.Fatalf("denied release: %v", ev)
				}
			}
			if (mode == "eof" || mode == "backend_error") && h.attempt.accountingSnapshot().OutputTokens != 7 {
				t.Fatal("actual provider accounting was discarded")
			}
			for _, kind := range h.recorder.recordedKinds() {
				if kind == aipapi.EventToolCallStarted || kind == aipapi.EventToolCallArgsDelta || kind == aipapi.EventToolCallFinished || kind == aipapi.EventUsageDelta || kind == aipapi.EventResponseFinished {
					t.Fatalf("denied release evidence: %v", kind)
				}
			}
			if mode == "prior_text" {
				found := false
				for _, ev := range events {
					found = found || ev.Kind == aipapi.EventTextDelta && ev.Delta == "earlier"
				}
				if !found {
					t.Fatal("earlier released text lost")
				}
			}
			if err := h.stream.Close(); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}
