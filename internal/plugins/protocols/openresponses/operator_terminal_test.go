package openresponses

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func operatorTerminalSM() *StateMachine {
	return NewStateMachine(EnvelopeMetadata{
		ResponseID: "resp_opterm",
		CreatedAt:  time.Unix(1_700_000_000, 0),
		Model:      "gpt-4o",
	}, aipapi.GenerationOptions{})
}

func TestEmitLimitTerminalFailure_RejectsUnsafeMessage(t *testing.T) {
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"", strings.Repeat("a", 257), "retry\nsecret", "retry\tsecret", "retry\x00secret", "retry\x7fsecret", "retry\xffsecret"} {
		t.Run(message, func(t *testing.T) {
			sm := operatorTerminalSM()
			if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
				t.Fatal(err)
			}
			events, err := sm.EmitLimitTerminalFailure(denial, message)
			if err != nil {
				t.Fatal(err)
			}
			var terminal *StreamEvent
			for i := range events {
				if events[i].Type == "response.failed" {
					terminal = &events[i]
				}
			}
			if terminal == nil || terminal.Response == nil {
				t.Fatal("no failed response emitted")
			}
			if got, want := string(terminal.Response.Error), `{"code":"rate_limit_exceeded","message":"request rate limit reached"}`; got != want {
				t.Fatalf("error = %s, want %s", got, want)
			}
		})
	}
}

func TestEmitLimitTerminalFailure_AttributionCode(t *testing.T) {
	denial, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonAttributionRequired,
		Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "unattributed_project",
		Scope: aipapi.LimitScopeUser, AttributionDimension: aipapi.LimitAttributionProject,
		Advice: aipapi.LimitAdviceDoNotRetry,
	})
	if err != nil {
		t.Fatal(err)
	}
	sm := operatorTerminalSM()
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		t.Fatal(err)
	}
	events, err := sm.EmitLimitTerminalFailure(denial, "trusted attribution required; attach trusted project attribution")
	if err != nil {
		t.Fatal(err)
	}
	var terminal *StreamEvent
	for i := range events {
		if events[i].Type == "response.failed" {
			terminal = &events[i]
		}
	}
	if terminal == nil || terminal.Response == nil {
		t.Fatal("no failed response emitted")
	}
	want := `{"code":"attribution_required","message":"trusted attribution required; attach trusted project attribution"}`
	if got := string(terminal.Response.Error); got != want {
		t.Fatalf("error = %s, want %s", got, want)
	}
}

func TestEmitOperatorTerminalFailure_WireErrorContent(t *testing.T) {
	sm := operatorTerminalSM()
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})

	events, err := sm.EmitOperatorTerminalFailure()
	if err != nil {
		t.Fatalf("EmitOperatorTerminalFailure: %v", err)
	}

	var failedEvent *StreamEvent
	for i := range events {
		if events[i].Type == "response.failed" {
			failedEvent = &events[i]
			break
		}
	}
	if failedEvent == nil {
		t.Fatal("no response.failed event emitted")
	}
	if failedEvent.Response == nil {
		t.Fatal("response.failed has nil Response")
	}

	var wireErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(failedEvent.Response.Error, &wireErr); err != nil {
		t.Fatalf("unmarshal wire error: %v", err)
	}
	if wireErr.Code != "server_error" {
		t.Errorf("code = %q, want server_error", wireErr.Code)
	}
	if wireErr.Message != "call terminated by operator" {
		t.Errorf("message = %q, want %q", wireErr.Message, "call terminated by operator")
	}
}

func TestEmitOperatorTerminalFailure_StateMachineSnapshot(t *testing.T) {
	sm := operatorTerminalSM()
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})

	events, err := sm.EmitOperatorTerminalFailure()
	if err != nil {
		t.Fatalf("EmitOperatorTerminalFailure: %v", err)
	}
	resource, data, err := sm.AccumulateResource()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"code":"server_error","message":"call terminated by operator"}`
	if string(resource.Error) != want || string(events[len(events)-1].Response.Error) != want {
		t.Fatalf("snapshot error=%s event error=%s", resource.Error, events[len(events)-1].Response.Error)
	}
	var snapshot WireResponseResource
	if err := json.Unmarshal(data, &snapshot); err != nil || string(snapshot.Error) != want {
		t.Fatalf("snapshot bytes error=%s decode=%v", snapshot.Error, err)
	}

	if sm.State() != StateTerminal {
		t.Errorf("State() = %v, want StateTerminal", sm.State())
	}
	if sm.Status() != "failed" {
		t.Errorf("Status() = %q, want failed", sm.Status())
	}
}

func TestEmitOperatorTerminalFailure_SingleTerminalEvent(t *testing.T) {
	sm := operatorTerminalSM()
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})

	events, err := sm.EmitOperatorTerminalFailure()
	if err != nil {
		t.Fatalf("EmitOperatorTerminalFailure: %v", err)
	}

	count := 0
	for _, ev := range events {
		if ev.Type == "response.failed" || ev.Type == "response.completed" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("terminal events = %d, want 1", count)
	}
}

func TestEmitOperatorTerminalFailure_AlreadyTerminalIsNoop(t *testing.T) {
	sm := operatorTerminalSM()
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseFinished})

	events, err := sm.EmitOperatorTerminalFailure()
	if err != nil {
		t.Fatalf("EmitOperatorTerminalFailure on terminal SM: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("expected no events on already-terminal SM, got %d", len(events))
	}
}

func TestEmitOperatorTerminalFailure_RejectionDoesNotTrustNextProviderError(t *testing.T) {
	sm := operatorTerminalSM()
	if events, err := sm.EmitOperatorTerminalFailure(); err == nil || len(events) != 0 {
		t.Fatalf("before-start failure: events=%v err=%v", events, err)
	}
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
		t.Fatal(err)
	}
	if _, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventError, ErrorCode: "server_error", ErrorMessage: "call terminated by operator"}); err != nil {
		t.Fatal(err)
	}
	resource, _, err := sm.AccumulateResource()
	if err != nil {
		t.Fatal(err)
	}
	if string(resource.Error) != `{"code":"server_error","message":"an internal system error occurred"}` {
		t.Fatalf("untrusted provider text escaped sanitizer: %s", resource.Error)
	}
}
