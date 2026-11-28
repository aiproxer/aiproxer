package protocols

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// SeparateLeadingUserToolResults projects leading result blocks to tool-role
// messages for protocols with separate tool turns. Ordinary user content
// follows the results. A result after other content stays in place for the
// target encoder to reject.
func SeparateLeadingUserToolResults(messages []aipapi.Message) []aipapi.Message {
	var out []aipapi.Message
	for i, message := range messages {
		if message.Role == aipapi.RoleUser && startsWithToolResult(message.Parts) {
			if out == nil {
				out = append(make([]aipapi.Message, 0, len(messages)), messages[:i]...)
			}
			for startsWithToolResult(message.Parts) {
				out = append(out, aipapi.Message{Role: aipapi.RoleTool, Parts: message.Parts[:1]})
				message.Parts = message.Parts[1:]
			}
			if len(message.Parts) == 0 {
				continue
			}
		}
		if out != nil {
			out = append(out, message)
		}
	}
	if out == nil {
		return messages
	}
	return out
}

func startsWithToolResult(parts []aipapi.Part) bool {
	return len(parts) > 0 && parts[0].Kind == aipapi.PartToolResult
}
