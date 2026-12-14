package responses

// Input projection for the public Responses request.
//
// # Authority
//
// The projection reads Call.Items only. ProjectCall converts the call
// once through the checked legacy projection (payload.go) before this
// file runs, so chronology and call ids come from the canonical call and
// not from a reconstructed copy.
//
// # What the public route accepts
//
// The documented preview contract is an `input` array of items: developer,
// user and assistant message items; function_call and function_call_output
// items; and one additional_tools item that carries the function catalogue.
// Explicit system-role items are rejected by the route, so system conversation
// text is folded into the instructions string by projectInstructions instead
// of reaching this file's message path.
//
// # Every arrived item is projected or the input is refused
//
// The projector never samples a projectable part and drops the rest. A form
// with no lawful public representation produces a ProjectionError with the
// canonical field and a stable reason; spec task 4.3 decides which supported
// request the preview policy admits, and spec task 8.2 owns optional reasoning
// replay. Two call-level members stay outside this file: internal
// Call.Extensions are hook bookkeeping with no wire carrier, and
// Call.SemanticExtensions are residual semantics that the envelope check
// refuses rather than drops.
import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// wireAdditionalToolsItem carries the canonical function catalogue.
//
// The documented way to supply function/custom tools on this route is a
// namespace or an additional_tools input item. The item is placed at the head
// of the input because a tool that becomes available in the middle of a
// conversation cannot serve the whole conversation, and because the canonical
// tool catalogue belongs to the request rather than to one turn.
type wireAdditionalToolsItem struct {
	Type  string     `json:"type"`
	Role  string     `json:"role"`
	Tools []wireTool `json:"tools"`
}

// wireTool is one function tool declaration.
type wireTool struct {
	Type        string               `json:"type"`
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Parameters  jsoncodec.RawMessage `json:"parameters,omitempty"`
}

// wireMessageItem is one message item in the input chronology.
type wireMessageItem struct {
	Type    string      `json:"type"`
	Role    aipapi.Role `json:"role"`
	Content []any       `json:"content"`
}

// wireInputText is one text content part.
type wireInputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// wireInputImage is one image content part. The canonical reference is the
// image URL the route takes; the canonical media type is redundant with a
// data URL and has no separate public field.
type wireInputImage struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

// wireInputFile is one file content part.
//
// The public input_file shape carries the file name and inline base64 payload
// and has no media-type field. The fixture matrix in payload_fixtures_test.go
// records that this is the documented, not yet live-proven, form.
type wireInputFile struct {
	Type     string `json:"type"`
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data"`
}

// wireFunctionCall is one assistant function call.
type wireFunctionCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// wireFunctionCallOutput is one tool result. The call id is the join key with
// the function_call item and is carried through unchanged.
type wireFunctionCallOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// projectInput projects the canonical conversation into the input array.
// The call carries item authority here: ProjectCall converted legacy input
// through the checked projection before calling.
func projectInput(call aipapi.Call) ([]any, error) {
	input := make([]any, 0, len(call.Items)+1)
	if len(call.Tools) > 0 {
		input = append(input, wireAdditionalToolsItem{
			Type:  "additional_tools",
			Role:  "developer",
			Tools: projectTools(call.Tools),
		})
	}
	for i, item := range call.Items {
		projected, err := projectItem(item, fmt.Sprintf("Items[%d]", i))
		if err != nil {
			return nil, err
		}
		input = append(input, projected...)
	}
	return input, nil
}

// projectTools preserves the canonical catalogue order.
func projectTools(tools []aipapi.ToolDef) []wireTool {
	out := make([]wireTool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, wireTool{
			Type:        "function",
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  tool.Parameters,
		})
	}
	return out
}

// projectItem projects one item-authority item.
func projectItem(item aipapi.Item, field string) ([]any, error) {
	switch item.Kind {
	case aipapi.ItemKindMessage:
		return projectItemMessage(item, field)
	case aipapi.ItemKindToolCall:
		if item.ToolCall == nil {
			return nil, projectionError(ProjectionReasonItemKind, field, "the tool call payload is missing")
		}
		return []any{wireFunctionCall{
			Type:      "function_call",
			CallID:    item.ToolCall.CallID,
			Name:      item.ToolCall.Name,
			Arguments: item.ToolCall.Arguments,
		}}, nil
	case aipapi.ItemKindToolResult:
		return projectToolResultItem(item, field)
	case aipapi.ItemKindReasoning:
		return nil, projectionError(ProjectionReasonReasoningReplay, field,
			"optional reasoning replay belongs to spec task 8.2")
	case aipapi.ItemKindItemReference:
		return nil, projectionError(ProjectionReasonItemReference, field,
			"an item reference names provider state the public HTTP route cannot resolve")
	case aipapi.ItemKindCompaction:
		return nil, projectionError(ProjectionReasonItemKind, field,
			"a compaction item has no public input carrier")
	case aipapi.ItemKindExtension:
		return nil, projectionError(ProjectionReasonItemKind, field,
			"an opaque extension item has no public input carrier")
	default:
		return nil, projectionError(ProjectionReasonItemKind, field,
			fmt.Sprintf("item kind %q has no public input carrier", item.Kind))
	}
}

// projectItemMessage projects one item-authority message item.
func projectItemMessage(item aipapi.Item, field string) ([]any, error) {
	if item.Phase != "" {
		return nil, projectionError(ProjectionReasonAssistantPhase, field+".Phase",
			"the assistant phase annotation has no pinned wire shape on this route")
	}
	switch item.Role {
	case aipapi.RoleSystem:
		// System text lives in the instructions string.
		return nil, nil
	case aipapi.RoleTool:
		return nil, projectionError(ProjectionReasonRole, field+".Role",
			"a tool-role message item carries no call id; project the result as a tool_result item")
	case aipapi.RoleDeveloper, aipapi.RoleUser, aipapi.RoleAssistant:
		content, err := projectItemContent(item.Content, item.Role, field)
		if err != nil {
			return nil, err
		}
		return []any{wireMessageItem{Type: "message", Role: item.Role, Content: content}}, nil
	default:
		return nil, projectionError(ProjectionReasonRole, field+".Role",
			fmt.Sprintf("role %q has no legal public input position", item.Role))
	}
}

// projectItemContent projects the content parts of one item-authority message
// item, preserving their order and count.
func projectItemContent(parts []aipapi.ContentPart, role aipapi.Role, field string) ([]any, error) {
	content := make([]any, 0, len(parts))
	for i, part := range parts {
		projected, err := projectItemContentPart(part, role, fmt.Sprintf("%s.Content[%d]", field, i))
		if err != nil {
			return nil, err
		}
		content = append(content, projected)
	}
	return content, nil
}

// projectItemContentPart projects one item-authority content part.
func projectItemContentPart(part aipapi.ContentPart, role aipapi.Role, field string) (any, error) {
	switch part.Kind {
	case aipapi.ContentPartText:
		return wireInputText{Type: "input_text", Text: part.Text}, nil
	case aipapi.ContentPartImageRef:
		if role == aipapi.RoleAssistant {
			return nil, projectionError(ProjectionReasonAssistantMedia, field,
				"an assistant message has no documented image input form on this route")
		}
		return wireInputImage{Type: "input_image", ImageURL: part.ImageRef}, nil
	case aipapi.ContentPartFileRef:
		if role == aipapi.RoleAssistant {
			return nil, projectionError(ProjectionReasonAssistantMedia, field,
				"an assistant message has no documented file input form on this route")
		}
		return projectFile(part.FileRef, part.FileData, part.FileName, field)
	case aipapi.ContentPartReasoning:
		return nil, projectionError(ProjectionReasonReasoningReplay, field,
			"optional reasoning replay belongs to spec task 8.2")
	default:
		return nil, projectionError(ProjectionReasonPart, field,
			fmt.Sprintf("content part kind %q has no lawful public input representation", part.Kind))
	}
}

// projectToolResultItem projects one item-authority tool result.
//
// The canonical item carries either the literal output string or structured
// parts. Only the output string has a pinned public wire shape; a structured
// result is refused rather than flattened into a string nobody documented.
func projectToolResultItem(item aipapi.Item, field string) ([]any, error) {
	if item.ToolResult == nil {
		return nil, projectionError(ProjectionReasonToolResult, field, "the tool result payload is missing")
	}
	if len(item.ToolResult.Parts) > 0 {
		return nil, projectionError(ProjectionReasonToolResult, field+".ToolResult",
			"structured tool result parts have no pinned public wire shape")
	}
	output := item.ToolResult.Output
	if item.ToolResult.RawOutput {
		decoded, err := toolResultText([]byte(output))
		if err != nil {
			return nil, projectionError(ProjectionReasonToolResult, field+".ToolResult", err.Error())
		}
		output = decoded
	}
	return []any{wireFunctionCallOutput{
		Type:   "function_call_output",
		CallID: item.ToolResult.CallID,
		Output: output,
	}}, nil
}

// projectFile projects one canonical file part.
//
// The route's file input carries inline bytes. A data-URL reference supplies
// them; inline FileData from the item authority supplies them directly. A file
// that exists only as an external reference has no bytes to send, so it is
// refused instead of being sent as an unproven file_url.
func projectFile(ref, data, name, field string) (any, error) {
	payload := data
	inline, hasInlineRef := inlineBase64Payload(ref)
	if payload == "" {
		if !hasInlineRef {
			return nil, projectionError(ProjectionReasonFileReference, field,
				"a file reference without an inline base64 data URL has no file_data representation")
		}
		payload = inline
	} else if hasInlineRef && inline != payload {
		return nil, projectionError(ProjectionReasonFileReference, field,
			"the inline file data and the data-URL payload disagree")
	}
	return wireInputFile{Type: "input_file", Filename: name, FileData: payload}, nil
}

// inlineBase64Payload extracts the payload of a base64 data URL.
func inlineBase64Payload(ref string) (string, bool) {
	const prefix = "data:"
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	comma := strings.IndexByte(ref, ',')
	if comma < 0 {
		return "", false
	}
	metadata := ref[len(prefix):comma]
	payload := ref[comma+1:]
	if payload == "" || !hasBase64Flag(metadata) {
		return "", false
	}
	return payload, true
}

// hasBase64Flag reports whether the data-URL metadata carries the base64
// extension as its last parameter. The flag is case-insensitive and must be a
// parameter (separated by ';'), not the media type itself.
func hasBase64Flag(metadata string) bool {
	separator := strings.LastIndexByte(metadata, ';')
	if separator < 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(metadata[separator+1:]), "base64")
}

// toolResultText renders a canonical tool-result content value as the output
// string. A JSON string is decoded once; any other JSON value keeps its text.
func toolResultText(raw jsoncodec.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	if !jsoncodec.Valid(trimmed) {
		return "", errors.New("the tool result content is not valid JSON")
	}
	if trimmed[0] == '"' {
		var text string
		if err := jsoncodec.Unmarshal(trimmed, &text); err != nil {
			return "", errors.New("the tool result content is not a JSON string")
		}
		return text, nil
	}
	return string(trimmed), nil
}
