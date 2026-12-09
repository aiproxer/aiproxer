package openresponses

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func makeStreamFailureSM() *proto.StateMachine {
	sm := proto.NewStateMachine(proto.EnvelopeMetadata{
		ResponseID: "resp_sf",
		CreatedAt:  time.Unix(1_700_000_000, 0),
		Model:      "gpt-4o",
	}, aipapi.GenerationOptions{})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventResponseStarted})
	_, _ = sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventMessageStarted})
	return sm
}

func TestStreamFailureEvents_OperatorTerminated_EmittedWireError(t *testing.T) {
	sm := makeStreamFailureSM()

	events, err := streamFailureEvents(sm, leglifecycle.ErrOperatorTerminated)
	if err != nil {
		t.Fatalf("streamFailureEvents: %v", err)
	}

	var failedEvent *proto.StreamEvent
	for i := range events {
		if events[i].Type == "response.failed" {
			failedEvent = &events[i]
			break
		}
	}
	if failedEvent == nil {
		t.Fatal("no response.failed event")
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

func TestStreamFailureEvents_OperatorTerminated_StateMachineTerminal(t *testing.T) {
	sm := makeStreamFailureSM()

	_, err := streamFailureEvents(sm, leglifecycle.ErrOperatorTerminated)
	if err != nil {
		t.Fatalf("streamFailureEvents: %v", err)
	}

	if sm.State() != proto.StateTerminal {
		t.Errorf("State() = %v, want StateTerminal", sm.State())
	}
	if sm.Status() != "failed" {
		t.Errorf("Status() = %q, want failed", sm.Status())
	}
}

func TestStreamFailureEvents_OperatorTerminated_SingleTerminalEvent(t *testing.T) {
	sm := makeStreamFailureSM()

	events, err := streamFailureEvents(sm, leglifecycle.ErrOperatorTerminated)
	if err != nil {
		t.Fatalf("streamFailureEvents: %v", err)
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

func TestStreamFailureEvents_ProviderErrorNotExposed(t *testing.T) {
	sm := makeStreamFailureSM()
	providerErr := errors.New("provider internal details with secret token abc123")

	events, err := streamFailureEvents(sm, providerErr)
	if err != nil {
		t.Fatalf("streamFailureEvents: %v", err)
	}

	for _, ev := range events {
		b, _ := json.Marshal(ev)
		s := string(b)
		if strings.Contains(s, "provider internal") || strings.Contains(s, "secret token") || strings.Contains(s, "abc123") {
			t.Errorf("provider error text leaked into wire event: %s", s)
		}
	}

	// Verify a response.failed was still emitted (failure is signaled, not silenced)
	found := false
	for _, ev := range events {
		if ev.Type == "response.failed" {
			found = true
		}
	}
	if !found {
		t.Error("no response.failed event for non-operator error")
	}
}

func TestStreamFailureEvents_ProviderError_NotOperatorMessage(t *testing.T) {
	sm := makeStreamFailureSM()

	events, err := streamFailureEvents(sm, errors.New("some backend error"))
	if err != nil {
		t.Fatalf("streamFailureEvents: %v", err)
	}

	for _, ev := range events {
		if ev.Response == nil {
			continue
		}
		b, _ := json.Marshal(ev.Response.Error)
		if strings.Contains(string(b), "call terminated by operator") {
			t.Error("non-operator error produced operator message")
		}
	}
}
