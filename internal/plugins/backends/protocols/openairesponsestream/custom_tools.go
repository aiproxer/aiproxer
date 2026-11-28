package openairesponsestream

import (
	"errors"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3/responses"
)

type customToolDraft struct {
	name, callID string
	index        int64
	input        strings.Builder
	done         bool
}

func (m *Mapper) CustomToolItemAdded(call responses.ResponseCustomToolCall, index int64) error {
	if strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.CallID) == "" ||
		strings.TrimSpace(call.Name) == "" || len(call.ID) > aipapi.MaxRefStringBytes ||
		len(call.CallID) > aipapi.MaxRefStringBytes || len(call.Name) > aipapi.MaxToolNameBytes ||
		call.Namespace != "" || call.Async || index < 0 {
		return errors.New("openairesponses: invalid custom tool call identity")
	}
	if d := m.customTools[call.ID]; d != nil {
		if d.callID != call.CallID || d.name != call.Name || d.index != index {
			return errors.New("openairesponses: conflicting custom tool call identity")
		}
		return nil
	}
	if len(m.customTools) >= aipapi.MaxItems {
		return errors.New("openairesponses: custom tool item limit exceeded")
	}
	if err := m.BeginCompleted(); err != nil {
		return err
	}
	if m.customTools == nil {
		m.customTools = make(map[string]*customToolDraft)
	}
	d := &customToolDraft{name: call.Name, callID: call.CallID, index: index}
	m.customTools[call.ID] = d
	if err := m.pushCustomTool(aipapi.EventToolCallStarted, call.ID, d, ""); err != nil {
		return err
	}
	if call.Input != "" {
		return m.CustomToolInputDelta(call.ID, index, call.Input)
	}
	return nil
}

func (m *Mapper) CustomToolInputDelta(itemID string, index int64, delta string) error {
	d := m.customTools[itemID]
	if d == nil || d.index != index || d.done {
		return errors.New("openairesponses: custom tool input delta without an active item")
	}
	if delta == "" {
		return nil
	}
	if len(delta) > aipapi.MaxToolParametersBytes-d.input.Len() ||
		len(delta) > aipapi.MaxPartJSONBytes-m.customInputBytes {
		return errors.New("openairesponses: custom tool input exceeds limit")
	}
	m.customInputBytes += len(delta)
	d.input.WriteString(delta)
	return m.pushCustomTool(aipapi.EventToolCallArgsDelta, itemID, d, delta)
}

func (m *Mapper) CustomToolInputDone(itemID string, index int64, input string) error {
	d := m.customTools[itemID]
	if d == nil || d.index != index {
		return errors.New("openairesponses: custom tool input completion without an active item")
	}
	rest, match := strings.CutPrefix(input, d.input.String())
	if !match || (d.done && rest != "") {
		return errors.New("openairesponses: conflicting custom tool input")
	}
	if d.done {
		return nil
	}
	if err := m.CustomToolInputDelta(itemID, index, rest); err != nil {
		return err
	}
	d.done = true
	return m.pushCustomTool(aipapi.EventToolCallFinished, itemID, d, "")
}

func (m *Mapper) CustomToolItemDone(call responses.ResponseCustomToolCall, index int64) error {
	if !call.JSON.Input.Valid() {
		return errors.New("openairesponses: custom tool call requires string input")
	}
	if err := m.CustomToolItemAdded(call, index); err != nil {
		return err
	}
	return m.CustomToolInputDone(call.ID, index, call.Input)
}

func (m *Mapper) pushCustomTool(kind aipapi.EventKind, itemID string, d *customToolDraft, delta string) error {
	return m.pending.Push(aipapi.Event{
		Kind: kind, CustomTool: true, ProviderToolItemID: itemID,
		ToolCallID: d.callID, ToolName: d.name, Delta: delta,
	})
}

func (m *Mapper) finishCustomTools() error {
	for _, d := range m.customTools {
		if !d.done {
			return errors.New("openairesponses: incomplete custom tool input")
		}
	}
	return nil
}
