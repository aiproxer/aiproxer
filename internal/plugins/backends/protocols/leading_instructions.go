package protocols

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// SplitOpenAILeadingInstructions projects the leading Chat or Responses system
// messages for backends with a separate instruction field. Both decoders map
// client developer messages to RoleSystem. Canonical RoleDeveloper may carry
// proxy-owned steering and stays in the history.
func SplitOpenAILeadingInstructions(call *aipapi.Call) ([]aipapi.Message, []string, error) {
	switch call.Invocation.Operation {
	case aipapi.OperationOpenAIChatCompletions, aipapi.OperationOpenAIResponses:
	default:
		return call.Messages, nil, nil
	}

	return SplitLeadingSystemInstructions(call.Messages)
}

// SplitLeadingSystemInstructions projects the contiguous leading system
// prefix into separate instruction blocks without moving later directives.
func SplitLeadingSystemInstructions(messages []aipapi.Message) ([]aipapi.Message, []string, error) {
	var text []string
	for i, message := range messages {
		if message.Role != aipapi.RoleSystem {
			return messages[i:], text, nil
		}
		for _, part := range message.Parts {
			if part.Kind != aipapi.PartText {
				return nil, nil, &aipapi.RejectError{Reason: "leading system message supports text parts only"}
			}
			if part.Text != "" {
				text = append(text, part.Text)
			}
		}
	}
	return nil, nil, &aipapi.RejectError{Reason: "conversation requires at least one non-system message"}
}
