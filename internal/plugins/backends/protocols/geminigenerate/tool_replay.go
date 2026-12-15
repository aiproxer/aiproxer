package geminigenerate

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"google.golang.org/genai"
)

func (b *contentBuilder) fillToolCallPart(p aipapi.Part) error {
	if strings.TrimSpace(p.ToolName) == "" {
		return &aipapi.RejectError{Reason: "gemini: assistant function call requires a tool name"}
	}
	var args map[string]any
	if err := jsoncodec.Unmarshal(p.Content, &args); err != nil || args == nil {
		return &aipapi.RejectError{Reason: "gemini: function call arguments must be a JSON object"}
	}
	if p.ToolCallID != "" {
		if b.toolNames == nil {
			b.toolNames = make(map[string]string)
		}
		if known := b.toolNames[p.ToolCallID]; known != "" && known != p.ToolName {
			return &aipapi.RejectError{Reason: "gemini: function call ID has conflicting tool names"}
		}
		b.toolNames[p.ToolCallID] = p.ToolName
	}
	b.nextPart().FunctionCall = &genai.FunctionCall{ID: p.ToolCallID, Name: p.ToolName, Args: args}
	return nil
}

func (b *contentBuilder) fillToolResponsePart(p aipapi.Part) error {
	name := p.ToolName
	known := b.toolNames[p.ToolCallID]
	if strings.TrimSpace(name) == "" {
		name = known
	}
	if name == "" {
		return &aipapi.RejectError{Reason: "gemini: tool result requires a name or a matching prior call"}
	}
	if known != "" && known != name {
		return &aipapi.RejectError{Reason: "gemini: tool result name does not match the prior function call"}
	}
	response, err := toolResponseObject(p)
	if err != nil {
		return err
	}
	b.nextPart().FunctionResponse = &genai.FunctionResponse{ID: p.ToolCallID, Name: name, Response: response}
	return nil
}

func toolResponseObject(p aipapi.Part) (map[string]any, error) {
	var value any = p.Text
	if len(p.Content) > 0 {
		if err := jsoncodec.Unmarshal(p.Content, &value); err != nil {
			return nil, &aipapi.RejectError{Reason: "gemini: invalid tool result JSON"}
		}
	}
	if text, ok := value.(string); ok && strings.HasPrefix(strings.TrimSpace(text), "{") {
		var object map[string]any
		if jsoncodec.Unmarshal([]byte(text), &object) == nil {
			value = object
		}
	}
	if object, ok := value.(map[string]any); ok && len(object) > 0 {
		return object, nil
	}
	// Gemini requires an object and the SDK omits an empty Response map.
	return map[string]any{"output": value}, nil
}
