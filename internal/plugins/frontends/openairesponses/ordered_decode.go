package openairesponses

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func inputMessageItems(message aipapi.Message) ([]aipapi.Item, error) {
	if err := validateInputMessage(message); err != nil {
		return nil, err
	}
	if message.Role == aipapi.RoleTool {
		part := message.Parts[0]
		if part.Kind != aipapi.PartToolResult {
			return nil, &aipapi.ProjectionError{Reason: aipapi.ProjectionReasonUnsupportedContent, Field: "Messages[0]", Detail: "tool role requires tool_result parts"}
		}
		result := &aipapi.ToolResultItem{CallID: part.ToolCallID, Name: part.ToolName}
		switch {
		case part.CustomTool:
			result.CustomOutput = append(jsoncodec.RawMessage(nil), part.Content...)
			result.ProviderItemID = part.ProviderToolItemID
		case part.Text != "":
			result.Output = part.Text
		default:
			result.Output = string(part.Content)
			result.RawOutput = part.Content != nil
		}
		return []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "tool-result-0", Status: aipapi.ItemStatusCompleted, ToolResult: result}}, nil
	}
	if message.Parts[0].CustomTool {
		part := message.Parts[0]
		var input string
		if err := jsoncodec.Unmarshal(part.Content, &input); err != nil {
			return nil, err
		}
		return []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ID: "tool-call-0", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{
			CallID: part.ToolCallID, Name: part.ToolName, Arguments: input, CustomArgumentJSON: string(part.Content), CustomTool: true, ProviderItemID: part.ProviderToolItemID,
		}}}, nil
	}
	content := make([]aipapi.ContentPart, 0, len(message.Parts))
	for _, part := range message.Parts {
		switch part.Kind {
		case aipapi.PartText:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text})
		case aipapi.PartImageRef:
			var annotation *aipapi.AnnotationPart
			if len(part.Content) > 0 {
				annotation = &aipapi.AnnotationPart{Type: "image_detail", Data: part.Content}
			}
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: part.ImageRef, ImageMIME: part.ImageMIME, Annotation: annotation})
		case aipapi.PartFileRef:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: part.FileRef, FileMIME: part.FileMIME, FileName: part.FileName})
		case aipapi.PartReasoning:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: part.Reasoning})
		}
	}
	return []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: message.Role, Content: content}}, nil
}

// These source-field errors precede ordered construction just as they did at
// the former projection boundary. Native inputs remain without envelopes.
func validateInputMessage(message aipapi.Message) error {
	if len(message.Parts) == 0 {
		return &aipapi.ValidationError{Field: "Messages[0].Parts", Message: "at least one part is required"}
	}
	for i, part := range message.Parts {
		field := fmt.Sprintf("Messages[0].Parts[%d]", i)
		bound := func(suffix string, n, max int, label string) error {
			if n > max {
				return &aipapi.ValidationError{Field: field + suffix, Message: fmt.Sprintf("%s %d bytes", label, max)}
			}
			return nil
		}
		var err error
		switch part.Kind {
		case aipapi.PartText:
			err = bound(".Text", len(part.Text), aipapi.MaxPartTextBytes, "text exceeds")
		case aipapi.PartImageRef:
			err = bound(".ImageRef", len(part.ImageRef), aipapi.MaxRefStringBytes, "exceeds")
			if err == nil {
				err = bound(".ImageMIME", len(part.ImageMIME), aipapi.MaxRefStringBytes, "exceeds")
			}
		case aipapi.PartFileRef:
			err = bound(".FileRef", len(part.FileRef), aipapi.MaxRefStringBytes, "exceeds")
			if err == nil {
				err = bound(".FileMIME", len(part.FileMIME), aipapi.MaxRefStringBytes, "exceeds")
			}
			if err == nil {
				err = bound(".FileName", len(part.FileName), aipapi.MaxRefStringBytes, "exceeds")
			}
		case aipapi.PartJSON:
			err = bound(".Content", len(part.Content), aipapi.MaxPartJSONBytes, "content exceeds")
		case aipapi.PartToolResult:
			err = bound(".ToolCallID", len(part.ToolCallID), aipapi.MaxRefStringBytes, "exceeds")
			if err == nil {
				err = bound(".ToolName", len(part.ToolName), aipapi.MaxToolNameBytes, "exceeds")
			}
			if err == nil {
				err = bound(".Text", len(part.Text), aipapi.MaxPartTextBytes, "text exceeds")
			}
			if err == nil {
				err = bound(".Content", len(part.Content), aipapi.MaxPartJSONBytes, "content exceeds")
			}
		case aipapi.PartReasoning:
			r := part.Reasoning
			err = bound(".Reasoning.Dialect", len(r.Dialect), aipapi.MaxReasoningDialectBytes, "dialect exceeds")
			if err == nil {
				err = bound(".Reasoning.Text", len(r.Text), aipapi.MaxReasoningTextBytes, "text exceeds")
			}
			if err == nil {
				err = bound(".Reasoning.Signature", len(r.Signature), aipapi.MaxReasoningSignatureBytes, "signature exceeds")
			}
			if err == nil {
				err = bound(".Reasoning.Opaque", len(r.Opaque), aipapi.MaxReasoningOpaqueBytes, "opaque exceeds")
			}
			if err == nil {
				err = bound(".Reasoning.ID", len(r.ID), aipapi.MaxRefStringBytes, "id exceeds")
			}
		}
		if err == nil {
			err = bound(".ToolCallID", len(part.ToolCallID), aipapi.MaxRefStringBytes, "exceeds")
		}
		if err == nil {
			err = bound(".ToolName", len(part.ToolName), aipapi.MaxRefStringBytes, "exceeds")
		}
		if err != nil {
			return err
		}
	}
	for i, part := range message.Parts {
		field := fmt.Sprintf("Messages[0].Parts[%d]", i)
		if part.CustomTool {
			if strings.TrimSpace(part.ToolCallID) == "" || len(part.ProviderToolItemID) > aipapi.MaxRefStringBytes {
				return &aipapi.ValidationError{Field: field, Message: "custom tool requires a call ID and a bounded provider item ID"}
			}
			raw := bytes.TrimSpace(part.Content)
			if part.Kind == aipapi.PartJSON {
				if strings.TrimSpace(part.ToolName) == "" || len(part.ToolName) > aipapi.MaxToolNameBytes || len(raw) == 0 || raw[0] != '"' || !jsoncodec.Valid(raw) {
					return &aipapi.ValidationError{Field: field, Message: "custom tool invocation requires a name and string input"}
				}
			} else if len(raw) == 0 || (raw[0] != '"' && raw[0] != '[') || !jsoncodec.Valid(raw) {
				return &aipapi.ValidationError{Field: field, Message: "custom tool result requires a string or content array"}
			}
		}
		if part.Kind == aipapi.PartReasoning && aipapi.ReasoningPayloadBytes(part.Reasoning) > aipapi.MaxReasoningBytesPerCall {
			return &aipapi.ValidationError{Field: field, Message: fmt.Sprintf("total reasoning payload exceeds %d bytes", aipapi.MaxReasoningBytesPerCall)}
		}
	}
	return nil
}
