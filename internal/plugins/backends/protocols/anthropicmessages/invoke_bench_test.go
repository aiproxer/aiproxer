package anthropicmessages

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkBuildSystemBlocks(b *testing.B) {
	call := &aipapi.Call{
		Instructions: []aipapi.Message{
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "Instruction 1"}}},
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "Instruction 2"}}},
		},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Sys 1"}, {Kind: aipapi.ContentPartText, Text: "Sys 2"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "User 1"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Sys 3"}, {Kind: aipapi.ContentPartText, Text: "Sys 4"}, {Kind: aipapi.ContentPartText, Text: "Sys 5"}}}},
	}

	for b.Loop() {
		_ = buildSystemBlocksWithCache(call, nil, false)
	}
}

func BenchmarkBuildAnthropicMessages(b *testing.B) {
	textItem := func(id string, role aipapi.Role, text string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	call := &aipapi.Call{
		Items: []aipapi.Item{
			textItem("s1", aipapi.RoleSystem, "Sys 1"),
			textItem("u1", aipapi.RoleUser, "User 1"),
			textItem("a1", aipapi.RoleAssistant, "Assistant 1"),
			textItem("u2", aipapi.RoleUser, "User 2"),
			textItem("a2", aipapi.RoleAssistant, "Assistant 2"),
			textItem("u3", aipapi.RoleUser, "User 3"),
		},
	}

	for b.Loop() {
		_, _ = buildAnthropicMessages(call)
	}
}

func BenchmarkUserPartsToBlocks(b *testing.B) {
	parts := make([]aipapi.Part, 100)
	for i := range 100 {
		parts[i] = aipapi.Part{
			Kind: aipapi.PartText,
			Text: "Hello, world!",
		}
	}

	for b.Loop() {
		_, _ = userPartsToBlocks(parts)
	}
}
