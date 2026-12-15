package openaicompat

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// legacyViewForCall derives the adapter-local legacy view for one wire
// The call is normalized to item authority on a local copy, then goes
// through checked projection, so unrepresentable items are rejected
// before any upstream I/O. The view is never retained.
func legacyViewForCall(call aipapi.Call) (aipapi.LegacyProjectionResult, error) {
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	normalized := call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		adapted, err := aipapi.AdaptCallForCandidate(normalized, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportedExtensions:      target.SupportedExtensions,
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("openaicompat: project ordered call: %w", err)
		}
		normalized = adapted
		if !normalized.HasItemAuthority() {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("openaicompat: project ordered call: %w", &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
		}
	}
	if !normalized.HasItemAuthority() {
		return aipapi.LegacyProjectionResult{Instructions: normalized.Instructions}, nil
	}
	if len(normalized.SemanticExtensions) > 0 {
		if err := aipapi.CheckProjectionFeasibility(normalized, target); err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("openaicompat: project ordered call: %w", err)
		}
		normalized.SemanticExtensions = nil
	}
	view, err := aipapi.ProjectItemsToLegacyView(normalized, target)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("openaicompat: project ordered call: %w", err)
	}
	return view, nil
}

func buildRequestBody(call aipapi.Call, model string, flavor Flavor, stream bool, hooks RequestHooks) ([]byte, error) {
	view, err := legacyViewForCall(call)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":  model,
		"stream": stream,
	}
	switch flavor {
	case FlavorChat:
		msgs, err := chatMessages(view)
		if err != nil {
			return nil, err
		}
		body["messages"] = msgs
		if stream {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
	case FlavorResponses:
		input, err := responsesInput(view)
		if err != nil {
			return nil, err
		}
		body["input"] = input
	default:
		return nil, fmt.Errorf("openaicompat: unknown flavor %q", flavor)
	}
	if call.Options.MaxOutputTokens != nil && *call.Options.MaxOutputTokens > 0 {
		if flavor == FlavorChat {
			body["max_completion_tokens"] = *call.Options.MaxOutputTokens
		} else {
			body["max_output_tokens"] = *call.Options.MaxOutputTokens
		}
	}
	if call.Options.Temperature != nil {
		body["temperature"] = *call.Options.Temperature
	}
	if len(call.Tools) > 0 {
		tools := make([]map[string]any, 0, len(call.Tools))
		for _, t := range call.Tools {
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if len(t.Parameters) > 0 {
				var params any
				if err := jsoncodec.Unmarshal(t.Parameters, &params); err == nil {
					fn["parameters"] = params
				}
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		body["tools"] = tools
	}
	for k, raw := range hooks.ExtraBody {
		k = strings.TrimSpace(k)
		if k == "" || len(raw) == 0 {
			continue
		}
		var v any
		if err := jsoncodec.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("openaicompat: extra body %q: %w", k, err)
		}
		body[k] = v
	}
	if hooks.MutateBody != nil {
		if err := hooks.MutateBody(body, call, model, flavor); err != nil {
			return nil, err
		}
	}
	out, err := jsoncodec.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("openaicompat: marshal body: %w", err)
	}
	return out, nil
}

func chatMessages(view aipapi.LegacyProjectionResult) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(view.Instructions)+len(view.Messages))
	for _, m := range view.Instructions {
		msg, err := chatMessage(m)
		if err != nil {
			return nil, err
		}
		if msg["role"] == "" {
			msg["role"] = "system"
		}
		out = append(out, msg)
	}
	for _, m := range view.Messages {
		msg, err := chatMessage(m)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("openaicompat: no messages")
	}
	return out, nil
}

func chatMessage(m aipapi.Message) (map[string]any, error) {
	role := string(m.Role)
	if role == "" {
		role = "user"
	}
	var textParts []string
	for _, p := range m.Parts {
		switch p.Kind {
		case aipapi.PartText:
			if p.Text != "" {
				textParts = append(textParts, p.Text)
			}
		case aipapi.PartToolResult:
			content := string(p.Content)
			if len(p.Content) == 0 {
				content = p.Text
			}
			return map[string]any{
				"role":         "tool",
				"tool_call_id": p.ToolCallID,
				"content":      content,
			}, nil
		default:
			return nil, unsupportedPartError(p.Kind)
		}
	}
	return map[string]any{
		"role":    role,
		"content": strings.Join(textParts, ""),
	}, nil
}

func responsesInput(view aipapi.LegacyProjectionResult) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(view.Messages))
	for _, m := range view.Messages {
		role := string(m.Role)
		if role == "" {
			role = "user"
		}
		var text strings.Builder
		for _, p := range m.Parts {
			switch p.Kind {
			case aipapi.PartText:
				text.WriteString(p.Text)
			case aipapi.PartToolResult:
				return nil, unsupportedPartError(p.Kind)
			default:
				return nil, unsupportedPartError(p.Kind)
			}
		}
		out = append(out, map[string]any{
			"role":    role,
			"content": text.String(),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("openaicompat: no input")
	}
	return out, nil
}

func unsupportedPartError(kind aipapi.PartKind) error {
	return fmt.Errorf("openaicompat: unsupported canonical content part %q; conversion is not implemented", kind)
}
