package codexclientcompat

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func detectCompatInput(call *aipapi.Call) compatInput {
	text, err := readCompatText(call.Instructions, call.Messages)
	if err != nil {
		panic(err)
	}
	return compatInput{agents: collectAgentCandidates(call), prompt: text}
}

func messageText(m aipapi.Message) string {
	var parts []string
	for _, p := range m.Parts {
		if p.Kind == aipapi.PartText && strings.TrimSpace(p.Text) != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func joinInstructionText(msgs []aipapi.Message) string {
	var parts []string
	for _, m := range msgs {
		if text := messageText(m); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
