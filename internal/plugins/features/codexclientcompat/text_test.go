package codexclientcompat

import (
	"encoding/json"
	"fmt"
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
	return messagesToOrderedItems(messages)
}

// messagesToOrderedItems builds the item-authority equivalent of a legacy
// message fixture: assistant JSON tool calls and tool results become
// tool items, remaining parts stay grouped as message content.
func messagesToOrderedItems(messages []aipapi.Message) []aipapi.Item {
	var items []aipapi.Item
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	toolResultItem := func(p aipapi.Part) aipapi.Item {
		result := &aipapi.ToolResultItem{CallID: p.ToolCallID, Name: p.ToolName}
		switch {
		case p.CustomTool:
			result.CustomOutput = append([]byte(nil), p.Content...)
			result.CustomOutputBlob = p.ContentBlob
			result.ProviderItemID = p.ProviderToolItemID
		case p.TextLen() > 0:
			result.Output, result.OutputBlob = p.Text, p.TextBlob
		default:
			result.Output, result.OutputBlob = string(p.Content), p.ContentBlob
			if p.ContentBlob != nil {
				result.Output = ""
			}
			result.RawOutput = p.Content != nil || p.ContentBlob != nil
		}
		return aipapi.Item{Kind: aipapi.ItemKindToolResult, ID: nextID("tool-result"), Status: aipapi.ItemStatusCompleted, ToolResult: result}
	}
	for _, msg := range messages {
		if msg.Role == aipapi.RoleTool {
			for _, p := range msg.Parts {
				items = append(items, toolResultItem(p))
			}
			continue
		}
		var buf []aipapi.Part
		flush := func() {
			if len(buf) == 0 {
				return
			}
			items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: nextID("msg"), Status: aipapi.ItemStatusCompleted, Role: msg.Role, Content: fixturePartsToContentParts(buf)})
			buf = nil
		}
		for _, p := range msg.Parts {
			switch {
			case p.Kind == aipapi.PartJSON && p.ToolCallID != "" && p.ToolName != "":
				flush()
				arguments := string(p.Content)
				var customArgumentJSON string
				if p.CustomTool {
					customArgumentJSON = string(p.Content)
					var decoded string
					if err := json.Unmarshal(p.Content, &decoded); err == nil {
						arguments = decoded
					}
				}
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: nextID("tool-call"), Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: p.ToolCallID, Name: p.ToolName, Arguments: arguments, CustomArgumentJSON: customArgumentJSON, CustomTool: p.CustomTool, ProviderItemID: p.ProviderToolItemID}})
			case p.Kind == aipapi.PartToolResult:
				flush()
				items = append(items, toolResultItem(p))
			default:
				buf = append(buf, p)
			}
		}
		flush()
	}
	return items
}

func fixturePartsToContentParts(parts []aipapi.Part) []aipapi.ContentPart {
	out := make([]aipapi.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartRefusal:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: p.Text, RefusalBlob: p.TextBlob, ChatRefusalContent: p.ChatRefusalContent})
		case aipapi.PartImageRef:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "image_detail", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: p.ImageRef, ImageMIME: p.ImageMIME, Annotation: ann})
		case aipapi.PartFileRef:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: p.FileRef, FileMIME: p.FileMIME, FileName: p.FileName})
		case aipapi.PartReasoning:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: p.Reasoning})
		case aipapi.PartToolResult:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartJSON:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "json_content", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(p.Content), Annotation: ann})
		default:
			if p.Text != "" {
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
			}
		}
	}
	return out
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
