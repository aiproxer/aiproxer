package geminigenerate

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"google.golang.org/genai"
)

func toolCallPart(p aipapi.Part, toolNames map[string]string) (*genai.Part, error) {
	if strings.TrimSpace(p.ToolName) == "" {
		return nil, &aipapi.RejectError{Reason: "gemini: assistant function call requires a tool name"}
	}
	var args map[string]any
	if err := jsoncodec.Unmarshal(p.Content, &args); err != nil || args == nil {
		return nil, &aipapi.RejectError{Reason: "gemini: function call arguments must be a JSON object"}
	}
	if p.ToolCallID != "" {
		if known := toolNames[p.ToolCallID]; known != "" && known != p.ToolName {
			return nil, &aipapi.RejectError{Reason: "gemini: function call ID has conflicting tool names"}
		}
		toolNames[p.ToolCallID] = p.ToolName
	}
	return &genai.Part{FunctionCall: &genai.FunctionCall{ID: p.ToolCallID, Name: p.ToolName, Args: args}}, nil
}

func toolResponsePart(p aipapi.Part, toolNames map[string]string) (*genai.Part, error) {
	name := p.ToolName
	known := toolNames[p.ToolCallID]
	if strings.TrimSpace(name) == "" {
		name = known
	}
	if name == "" {
		return nil, &aipapi.RejectError{Reason: "gemini: tool result requires a name or a matching prior call"}
	}
	if known != "" && known != name {
		return nil, &aipapi.RejectError{Reason: "gemini: tool result name does not match the prior function call"}
	}
	response, err := toolResponseObject(p)
	if err != nil {
		return nil, err
	}
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: p.ToolCallID, Name: name, Response: response}}, nil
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
