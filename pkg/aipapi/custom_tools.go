package aipapi

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// CustomToolFormat describes how a freeform tool accepts input. An empty type
// is an omitted format; it has the same input semantics as explicit text.
type CustomToolFormat struct {
	Type       string `json:"type,omitempty"`
	Syntax     string `json:"syntax,omitempty"`
	Definition string `json:"definition,omitempty"`
}

func (t ToolDef) validateCustom() error {
	if t.Custom == nil {
		return nil
	}
	if len(t.Parameters) != 0 {
		return errors.New("custom tool cannot declare function parameters")
	}
	f := t.Custom
	switch f.Type {
	case "", "text":
		if f.Syntax != "" || f.Definition != "" {
			return errors.New("text tool format cannot set grammar fields")
		}
	case "grammar":
		if f.Syntax != "lark" && f.Syntax != "regex" {
			return errors.New("grammar syntax must be lark or regex")
		}
		if f.Definition == "" || len(f.Definition) > MaxToolParametersBytes {
			return fmt.Errorf("grammar definition must contain 1 to %d bytes", MaxToolParametersBytes)
		}
	default:
		return errors.New("custom tool format must be text or grammar")
	}
	return nil
}

func validateCustomToolPart(p Part) error {
	if !p.CustomTool {
		if p.ProviderToolItemID != "" {
			return errors.New("provider tool item ID requires a custom tool part")
		}
		return nil
	}
	if strings.TrimSpace(p.ToolCallID) == "" || len(p.ProviderToolItemID) > MaxRefStringBytes {
		return errors.New("custom tool requires a call ID and a bounded provider item ID")
	}
	switch p.Kind {
	case PartJSON:
		if strings.TrimSpace(p.ToolName) == "" || len(p.ToolName) > MaxToolNameBytes ||
			!validCustomToolJSON(p.Content, `"`) {
			return errors.New("custom tool invocation requires a name and string input")
		}
	case PartToolResult:
		valid := false
		if p.ContentBlob == nil {
			valid = validCustomToolJSON(p.Content, `"[`)
		} else {
			var err error
			valid, err = p.ContentBlob.validJSON(`"[`)
			if err != nil {
				return fmt.Errorf("tool result content: %w", err)
			}
		}
		if !valid {
			return errors.New("custom tool result requires a string or content array")
		}
	default:
		return errors.New("custom tool metadata requires a call or result part")
	}
	return nil
}

func validCustomToolJSON(raw []byte, allowedStarts string) bool {
	content := bytes.TrimSpace(raw)
	return len(content) > 0 && strings.IndexByte(allowedStarts, content[0]) >= 0 && jsoncodec.Valid(content)
}

func validateCustomToolEvent(ev *Event) error {
	if !ev.CustomTool {
		if ev.ProviderToolItemID != "" {
			return &ValidationError{Field: "ProviderToolItemID", Message: "requires a custom tool lifecycle"}
		}
		return nil
	}
	switch ev.Kind {
	case EventToolCallStarted, EventToolCallArgsDelta, EventToolCallFinished:
	default:
		return &ValidationError{Field: "CustomTool", Message: "requires a tool lifecycle event"}
	}
	if strings.TrimSpace(ev.ToolCallID) == "" {
		return &ValidationError{Field: "ToolCallID", Message: "required for a custom tool lifecycle"}
	}
	if strings.TrimSpace(ev.ProviderToolItemID) == "" || len(ev.ProviderToolItemID) > MaxRefStringBytes {
		return &ValidationError{Field: "ProviderToolItemID", Message: "a bounded provider item ID is required for a custom tool lifecycle"}
	}
	return nil
}
