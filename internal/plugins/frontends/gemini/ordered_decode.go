package gemini

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func itemIDString(prefix string, idx int) string {
	var buf [32]byte
	b := append(buf[:0], prefix...)
	b = append(b, '-')
	b = strconv.AppendInt(b, int64(idx), 10)
	return string(b)
}

func contentItems(messages []aipapi.Message) ([]aipapi.Item, error) {
	if err := validateContentMessages(messages); err != nil {
		return nil, err
	}
	items := make([]aipapi.Item, 0, countContentItems(messages))
	var seenCalls map[string]int
	appendItem := func(item aipapi.Item, prefix string) {
		item.ID = itemIDString(prefix, len(items))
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
		for pi := range message.Parts {
			part := message.Parts[pi]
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
				if seenCalls == nil {
					seenCalls = make(map[string]int)
				}
				seenCalls[part.ToolCallID]++
			default:
				if content == nil {
					content = make([]aipapi.ContentPart, 0, len(message.Parts)-pi)
				}
				switch part.Kind {
				case aipapi.PartText:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text})
				case aipapi.PartImageRef:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: part.ImageRef, ImageMIME: part.ImageMIME})
				case aipapi.PartFileRef:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: part.FileRef, FileMIME: part.FileMIME, FileName: part.FileName})
				case aipapi.PartJSON:
					content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(part.Content), Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: part.Content}})
				case aipapi.PartReasoning:
					cp := aipapi.ContentPart{Kind: aipapi.ContentPartReasoning}
					if part.Reasoning != nil {
						rp := *part.Reasoning
						if rp.Opaque != nil {
							rp.Opaque = append(jsoncodec.RawMessage(nil), rp.Opaque...)
						}
						cp.Reasoning = &rp
					}
					content = append(content, cp)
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

func countContentItems(messages []aipapi.Message) int {
	n := 0
	for _, message := range messages {
		inRun := false
		for _, part := range message.Parts {
			if part.Kind == aipapi.PartToolResult || (part.Kind == aipapi.PartJSON && message.Role == aipapi.RoleAssistant) {
				n++
				inRun = false
			} else if !inRun {
				n++
				inRun = true
			}
		}
	}
	return n
}

func partValidationField(i, j int, suffix string) string {
	return "Messages[" + strconv.Itoa(i) + "].Parts[" + strconv.Itoa(j) + "]" + suffix
}

func boundValidationError(i, j int, suffix string, valueLen, max int, label string) error {
	if valueLen > max {
		return &aipapi.ValidationError{Field: partValidationField(i, j, suffix), Message: fmt.Sprintf("%s %d bytes", label, max)}
	}
	return nil
}

// Preserve the source-field errors previously returned by canonical legacy
// validation, including its bounds-before-shape ordering.
func validateContentMessages(messages []aipapi.Message) error {
	for i, message := range messages {
		for j, part := range message.Parts {
			var err error
			switch part.Kind {
			case aipapi.PartText:
				err = boundValidationError(i, j, ".Text", len(part.Text), aipapi.MaxPartTextBytes, "text exceeds")
			case aipapi.PartImageRef:
				err = boundValidationError(i, j, ".ImageRef", len(part.ImageRef), aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = boundValidationError(i, j, ".ImageMIME", len(part.ImageMIME), aipapi.MaxRefStringBytes, "exceeds")
				}
			case aipapi.PartFileRef:
				err = boundValidationError(i, j, ".FileRef", len(part.FileRef), aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = boundValidationError(i, j, ".FileMIME", len(part.FileMIME), aipapi.MaxRefStringBytes, "exceeds")
				}
				if err == nil {
					err = boundValidationError(i, j, ".FileName", len(part.FileName), aipapi.MaxRefStringBytes, "exceeds")
				}
			case aipapi.PartJSON:
				err = boundValidationError(i, j, ".Content", len(part.Content), aipapi.MaxPartJSONBytes, "content exceeds")
			case aipapi.PartReasoning:
				if part.Reasoning != nil {
					err = boundValidationError(i, j, ".Reasoning.Text", len(part.Reasoning.Text), aipapi.MaxReasoningTextBytes, "text exceeds")
					if err == nil {
						err = boundValidationError(i, j, ".Reasoning.Opaque", len(part.Reasoning.Opaque), aipapi.MaxReasoningOpaqueBytes, "opaque exceeds")
					}
					if err == nil {
						err = boundValidationError(i, j, ".Reasoning.Signature", len(part.Reasoning.Signature), aipapi.MaxReasoningSignatureBytes, "signature exceeds")
					}
				}
			case aipapi.PartToolResult:
				err = boundValidationError(i, j, ".ToolCallID", len(part.ToolCallID), aipapi.MaxRefStringBytes, "exceeds")
				if err == nil {
					err = boundValidationError(i, j, ".ToolName", len(part.ToolName), aipapi.MaxToolNameBytes, "exceeds")
				}
				if err == nil && part.ToolName != strings.TrimSpace(part.ToolName) {
					err = &aipapi.ValidationError{Field: partValidationField(i, j, ".ToolName"), Message: "must not contain leading or trailing whitespace"}
				}
				if err == nil {
					err = boundValidationError(i, j, ".Text", len(part.Text), aipapi.MaxPartTextBytes, "text exceeds")
				}
			}
			if err == nil {
				err = boundValidationError(i, j, ".ToolCallID", len(part.ToolCallID), aipapi.MaxRefStringBytes, "exceeds")
			}
			if err == nil {
				err = boundValidationError(i, j, ".ToolName", len(part.ToolName), aipapi.MaxRefStringBytes, "exceeds")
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
				return &aipapi.ValidationError{Field: partValidationField(i, j, ""), Message: detail}
			}
		}
	}
	return nil
}
