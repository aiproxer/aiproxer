package openailegacy

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
)

var errUnsupportedCustomToolResult = aipapi.RecoverablePreOutputError(&aipapi.RejectError{
	Reason: "openailegacy: custom tool output requires a string or text parts",
})

func customToolResultMessage(p aipapi.Part) (openai.ChatCompletionMessageParamUnion, error) {
	var text *string
	if err := jsoncodec.Unmarshal(p.Content, &text); err == nil && text != nil {
		return openai.ToolMessage(*text, p.ToolCallID), nil
	}
	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(p.Content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parts); err != nil || len(parts) == 0 {
		return openai.ChatCompletionMessageParamUnion{}, errUnsupportedCustomToolResult
	}
	content := make([]openai.ChatCompletionContentPartTextParam, 0, len(parts))
	for _, part := range parts {
		if part.Type != "input_text" || part.Text == nil {
			return openai.ChatCompletionMessageParamUnion{}, errUnsupportedCustomToolResult
		}
		content = append(content, openai.ChatCompletionContentPartTextParam{Text: *part.Text})
	}
	return openai.ToolMessage(content, p.ToolCallID), nil
}

type customToolInput struct {
	Input string `json:"input"`
}

func customToolInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"input": map[string]string{"type": "string"},
		},
		"required":             []string{"input"},
		"additionalProperties": false,
	}
}

func chatCaps(caps aipapi.BackendCaps, official bool) aipapi.BackendCaps {
	_, tools := caps[aipapi.CapabilityTools]
	caps = assistantRefusalCaps(caps)
	caps[aipapi.CapabilityOrderedItems] = struct{}{}
	if official {
		caps[aipapi.CapabilityOpaqueExtensions] = struct{}{}
	}
	if tools {
		caps[aipapi.CapabilityCustomToolProjection] = struct{}{}
	}
	return caps
}

func projectedCustomNames(tools []aipapi.ToolDef) map[string]struct{} {
	var projected map[string]struct{}
	for _, tool := range tools {
		if tool.Custom == nil {
			continue
		}
		if projected == nil {
			projected = make(map[string]struct{})
		}
		projected[tool.Name] = struct{}{}
	}
	return projected
}

var errCustomToolWrapper = aipapi.RecoverablePreOutputError(errors.New("openailegacy: custom tool reply requires a function object with exactly one string input"))

func unwrapCustomToolInput(args string) (string, error) {
	d := jsoncodec.NewDecoder(strings.NewReader(args))
	tok, err := d.Token()
	if err != nil || tok != jsoncodec.Delim('{') {
		return "", errCustomToolWrapper
	}
	tok, err = d.Token()
	if err != nil || tok != "input" {
		return "", errCustomToolWrapper
	}
	var input *string
	if err := d.Decode(&input); err != nil || input == nil {
		return "", errCustomToolWrapper
	}
	tok, err = d.Token()
	if err != nil || tok != jsoncodec.Delim('}') {
		return "", errCustomToolWrapper
	}
	if _, err := d.Token(); err != io.EOF {
		return "", errCustomToolWrapper
	}
	return *input, nil
}

type projectedToolCall struct {
	args strings.Builder
	name string
}

// customToolProjection holds the unresolved portion of one provider attempt.
// The start stays in its original position, and validated input is published
// where the provider closed the call. A malformed wrapper releases neither.
type customToolProjection struct {
	names     map[string]struct{}
	open      map[string]*projectedToolCall
	held      []aipapi.Event
	heldBytes int
	maxEvents int
}

func newCustomToolProjection(names map[string]struct{}, maxEvents int) customToolProjection {
	if maxEvents <= 0 || maxEvents > aipapi.MaxItems {
		maxEvents = aipapi.MaxItems
	}
	return customToolProjection{names: names, maxEvents: maxEvents}
}

func (p *customToolProjection) push(ev aipapi.Event, emit func(aipapi.Event) error) error {
	if len(p.names) == 0 {
		return emit(ev)
	}
	if ev.Kind == aipapi.EventResponseFinished && len(p.open) > 0 {
		return errCustomToolWrapper
	}
	switch ev.Kind {
	case aipapi.EventToolCallStarted:
		if _, ok := p.names[ev.ToolName]; ok {
			if ev.ToolCallID == "" || len(ev.ToolCallID) > aipapi.MaxRefStringBytes-4 || p.open[ev.ToolCallID] != nil {
				return errCustomToolWrapper
			}
			if p.open == nil {
				p.open = make(map[string]*projectedToolCall)
			}
			p.open[ev.ToolCallID] = &projectedToolCall{name: ev.ToolName}
			ev = projectedCustomEvent(ev.Kind, ev.ToolCallID, ev.ToolName, "")
		}
	case aipapi.EventToolCallArgsDelta:
		if call := p.open[ev.ToolCallID]; call != nil {
			if len(ev.Delta) > aipapi.MaxToolParametersBytes-call.args.Len() ||
				len(ev.Delta) > aipapi.MaxPartJSONBytes-p.heldBytes {
				return errCustomToolWrapper
			}
			p.heldBytes += len(ev.Delta)
			call.args.WriteString(ev.Delta)
			return nil
		}
	case aipapi.EventToolCallFinished:
		if call := p.open[ev.ToolCallID]; call != nil {
			input, err := unwrapCustomToolInput(call.args.String())
			if err != nil {
				return err
			}
			p.heldBytes -= call.args.Len()
			if input != "" {
				if err := p.hold(projectedCustomEvent(aipapi.EventToolCallArgsDelta, ev.ToolCallID, call.name, input)); err != nil {
					return err
				}
			}
			ev = projectedCustomEvent(ev.Kind, ev.ToolCallID, call.name, "")
			delete(p.open, ev.ToolCallID)
		}
	}
	if len(p.open) == 0 && len(p.held) == 0 {
		return emit(ev)
	}
	if err := p.hold(ev); err != nil {
		return err
	}
	if len(p.open) > 0 {
		return nil
	}
	for _, pending := range p.held {
		if err := emit(pending); err != nil {
			return err
		}
	}
	p.held = nil
	p.heldBytes = 0
	return nil
}

func (p *customToolProjection) hold(ev aipapi.Event) error {
	size := ev.PayloadBytes()
	if len(p.held) >= p.maxEvents || size > aipapi.MaxPartJSONBytes-p.heldBytes {
		return errCustomToolWrapper
	}
	p.held = append(p.held, ev)
	p.heldBytes += size
	return nil
}

func projectedCustomEvent(kind aipapi.EventKind, callID, name, input string) aipapi.Event {
	return aipapi.Event{
		Kind: kind, CustomTool: true, ProviderToolItemID: "ctc_" + callID,
		ToolCallID: callID, ToolName: name, Delta: input,
	}
}

func restoreCustomCompletions(events []aipapi.Event, names map[string]struct{}) ([]aipapi.Event, error) {
	if len(names) == 0 {
		return events, nil
	}
	p := newCustomToolProjection(names, 0)
	out := make([]aipapi.Event, 0, len(events))
	emit := func(ev aipapi.Event) error {
		out = append(out, ev)
		return nil
	}
	for _, ev := range events {
		if err := p.push(ev, emit); err != nil {
			return nil, err
		}
	}
	return out, nil
}
