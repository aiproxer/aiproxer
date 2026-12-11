package gemini

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func contentItems(messages []aipapi.Message) ([]aipapi.Item, error) {
	if err := validateContentMessages(messages); err != nil {
		return nil, err
	}
	var items []aipapi.Item
	seenCalls := make(map[string]int)
	appendItem := func(item aipapi.Item, prefix string) {
		item.ID = fmt.Sprintf("%s-%d", prefix, len(items))
		item.Status = aipapi.ItemStatusCompleted
		items = append(items, item)
	}
	for _, message := range messages {
		start := len(items)
		unavailable := false
		var content []aipapi.ContentPart
		flush := func() {
			if len(content) != 0 {
				appendItem(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: message.Role, Content: content}, "msg")
				content = nil
			}
		}
		for _, part := range message.Parts {
			switch {
			case part.Kind == aipapi.PartToolResult:
				flush()
				appendItem(aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
					CallID: part.ToolCallID, Name: part.ToolName, Output: part.Text,
				}}, "tool-result")
				unavailable = unavailable || seenCalls[part.ToolCallID] != 1
			case part.Kind == aipapi.PartJSON && message.Role == aipapi.RoleAssistant:
				flush()
				appendItem(aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{
					CallID: part.ToolCallID, Name: part.ToolName, Arguments: string(part.Content),
				}}, "tool-call")
				unavailable = unavailable || seenCalls[part.ToolCallID] != 0
				seenCalls[part.ToolCallID]++
			default:
				switch part.Kind {
				case aipapi.PartText:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text})
				case aipapi.PartImageRef:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: part.ImageRef, ImageMIME: part.ImageMIME})
				case aipapi.PartFileRef:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: part.FileRef, FileMIME: part.FileMIME, FileName: part.FileName})
				case aipapi.PartJSON:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(part.Content), Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: part.Content}})
				}
			}
		}
		flush()
		aipapi.SetMessageEnvelopes(items[start:], message, aipapi.MessageOriginMessages)
		if unavailable {
			for i := start; i < len(items); i++ {
				items[i].MessageEnvelope.ToolCorrelationUnavailable = true
			}
		}
	}
	return items, nil
}

// Preserve the source-field errors previously returned by canonical legacy
// validation, including its bounds-before-shape ordering.
func validateContentMessages(messages []aipapi.Message) error {
	for i, message := range messages {
		for j, part := range message.Parts {
			field := fmt.Sprintf("Messages[%d].Parts[%d]", i, j)
			bound := func(suffix, value string, max int, label string) error {
				if len(value) > max {
					return &aipapi.ValidationError{Field: field + suffix, Message: fmt.Sprintf("%s %d bytes", label, max)}
				}
				return nil
			}
			var err error
			switch part.Kind {
			case aipapi.PartText:
				err = bound(".Text", part.Text, aipapi.MaxPartTextBytes, "text exceeds")
			case aipapi.PartImageRef:
				err = bound(".ImageRef", part.ImageRef, aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = bound(".ImageMIME", part.ImageMIME, aipapi.MaxRefStringBytes, "exceeds")
				}
			case aipapi.PartFileRef:
				err = bound(".FileRef", part.FileRef, aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = bound(".FileMIME", part.FileMIME, aipapi.MaxRefStringBytes, "exceeds")
				}
				if err == nil {
					err = bound(".FileName", part.FileName, aipapi.MaxRefStringBytes, "exceeds")
				}
			case aipapi.PartJSON:
				err = bound(".Content", string(part.Content), aipapi.MaxPartJSONBytes, "content exceeds")
			case aipapi.PartToolResult:
				err = bound(".ToolCallID", part.ToolCallID, aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = bound(".ToolName", part.ToolName, aipapi.MaxToolNameBytes, "exceeds")
				}
				if err == nil && part.ToolName != strings.TrimSpace(part.ToolName) {
					err = &aipapi.ValidationError{Field: field + ".ToolName", Message: "must not contain leading or trailing whitespace"}
				}
				if err == nil {
					err = bound(".Text", part.Text, aipapi.MaxPartTextBytes, "text exceeds")
				}
			}
			if err == nil {
				err = bound(".ToolCallID", part.ToolCallID, aipapi.MaxRefStringBytes, "exceeds")
			}
			if err == nil {
				err = bound(".ToolName", part.ToolName, aipapi.MaxRefStringBytes, "exceeds")
			}
			if err != nil {
				return err
			}
		}
	}
	for i, message := range messages {
		for j, part := range message.Parts {
			if part.Kind != aipapi.PartJSON {
				continue
			}
			detail := ""
			switch {
			case !utf8.Valid(part.Content):
				detail = "json part Content must be valid UTF-8"
			case !jsoncodec.Valid(part.Content):
				detail = "json part Content must be valid JSON"
			}
			if detail != "" {
				return &aipapi.ValidationError{Field: fmt.Sprintf("Messages[%d].Parts[%d]", i, j), Message: detail}
			}
		}
	}
	return nil
}
