package openairesponses

import (
	"bytes"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

var errCustomToolRequiresCanonicalDecode = errors.New("openairesponses: custom tool requires canonical decode")

func customToolCallWireObject(id, callID, name, input, status string) map[string]any {
	return map[string]any{
		"type": "custom_tool_call", "id": id, "call_id": callID, "name": name,
		"input": input, "status": status,
	}
}

func isCustomToolHistory(kind string) bool {
	return kind == "custom_tool_call" || kind == "custom_tool_call_output"
}

func parseCustomToolDeclaration(raw jsoncodec.RawMessage) (aipapi.ToolDef, error) {
	var wire struct {
		Type        string                  `json:"type"`
		Name        string                  `json:"name"`
		Description string                  `json:"description"`
		Format      aipapi.CustomToolFormat `json:"format"`
	}
	decoder := jsoncodec.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return aipapi.ToolDef{}, errors.New("invalid custom tool declaration")
	}
	if strings.TrimSpace(wire.Name) == "" {
		return aipapi.ToolDef{}, errors.New("custom tool name is required")
	}
	return aipapi.ToolDef{Name: wire.Name, Description: wire.Description, Custom: &wire.Format}, nil
}

func parseCustomToolInputItem(raw jsoncodec.RawMessage, kind string) (aipapi.Message, error) {
	var wire struct {
		Type   string               `json:"type"`
		ID     string               `json:"id"`
		CallID string               `json:"call_id"`
		Name   string               `json:"name"`
		Input  jsoncodec.RawMessage `json:"input"`
		Output jsoncodec.RawMessage `json:"output"`
		Status string               `json:"status"`
	}
	decoder := jsoncodec.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return aipapi.Message{}, errors.New("openairesponses: invalid custom tool history item")
	}
	part := aipapi.Part{
		CustomTool:         true,
		ProviderToolItemID: wire.ID,
		ToolCallID:         wire.CallID,
		ToolName:           wire.Name,
	}
	if kind == "custom_tool_call" {
		if len(wire.Output) != 0 {
			return aipapi.Message{}, errors.New("openairesponses: custom tool call cannot include output")
		}
		if !utf8.Valid(wire.Input) {
			return aipapi.Message{}, errors.New("openairesponses: custom tool input contains invalid UTF-8")
		}
		part.Kind = aipapi.PartJSON
		part.Content = wire.Input
		return aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{part}}, nil
	}
	if len(wire.Input) != 0 || wire.Name != "" {
		return aipapi.Message{}, errors.New("openairesponses: custom tool output cannot include call fields")
	}
	part.Kind = aipapi.PartToolResult
	part.Content = wire.Output
	return aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{part}}, nil
}
