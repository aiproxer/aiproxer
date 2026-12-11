package codexclientcompat

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func detectCompatInput(call *aipapi.Call) compatInput {
	text, err := readCompatText(call.Instructions)
	if err != nil {
		panic(err)
	}
	itemsText, err := readCompatTextItems(call.Items)
	if err != nil {
		panic(err)
	}
	text.merge(itemsText)
	return compatInput{agents: collectAgentCandidates(call), prompt: text}
}

func orderedFixtureItems(messages []aipapi.Message) []aipapi.Item {
	items, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{Messages: messages}, aipapi.DefaultOrderedItemProjectionTarget())
	if err != nil {
		panic(err)
	}
	return items
}

func fixtureMessages(call *aipapi.Call) []aipapi.Message {
	view, err := aipapi.ProjectItemsToLegacyView(*call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	if err != nil {
		panic(err)
	}
	return view.Messages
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
