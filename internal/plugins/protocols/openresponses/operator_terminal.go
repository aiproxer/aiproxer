package openresponses

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// EmitOperatorTerminalFailure admits a fixed, locally trusted terminal message.
// Provider error events continue through the ordinary sanitizer.
func (sm *StateMachine) EmitOperatorTerminalFailure() ([]StreamEvent, error) {
	return sm.emitLocalTerminalFailure("server_error", "call terminated by operator")
}

// EmitLimitTerminalFailure accepts the normalized local refusal and its
// bounded, classified message from the frontend, not a provider error event.
func (sm *StateMachine) EmitLimitTerminalFailure(denial *aipapi.LimitDenialError, message string) ([]StreamEvent, error) {
	code := "server_error"
	switch denial.Details().Class {
	case aipapi.LimitClassCaller:
		code = "rate_limit_exceeded"
		if denial.Details().Advice == aipapi.LimitAdviceDoNotRetry {
			code = "attribution_required"
		}
	case aipapi.LimitClassOverload:
	default:
		return sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventError, ErrorCode: "backend_error", ErrorMessage: "Backend execution failed"})
	}
	if message == "" || len(message) > aipapi.MaxClientMessageBytes || aipapi.NormalizeClientMessage(message) != message {
		message = denial.Error()
	}
	return sm.emitLocalTerminalFailure(code, message)
}

func (sm *StateMachine) emitLocalTerminalFailure(code, message string) ([]StreamEvent, error) {
	if sm.state == StateTerminal {
		return nil, nil
	}
	sm.localTerminalMessage = message
	events, err := sm.ProcessCanonicalEvent(aipapi.Event{Kind: aipapi.EventError, ErrorCode: code, ErrorMessage: message})
	if err != nil {
		sm.localTerminalMessage = ""
	}
	return events, err
}
