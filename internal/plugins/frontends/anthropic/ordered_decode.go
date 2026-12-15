package anthropic

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func parseAnthropicItems(raw []jsoncodec.RawMessage, serveEmptySystem, rejectControls bool) ([]aipapi.Item, []int, EmptySystemCarrierReduction, ContentSystemControlReduction, bool, error) {
	out := make([]aipapi.Item, 0, len(raw))
	messageIndex := make([]int, len(raw))
	for i := range messageIndex {
		messageIndex[i] = -1
	}
	var reduction EmptySystemCarrierReduction
	var contentControls ContentSystemControlReduction
	firstCarrier, messages := 0, 0
	complete := true
	seenCalls := make(map[string]int)
	for i, rawMessage := range raw {
		group, facts, err := parseAnthropicItemMessage(rawMessage, i)
		if err != nil {
			if errors.Is(err, errEmptySystemCarrier) && serveEmptySystem {
				if rejectControls && facts.declaresAny() {
					return nil, nil, reduction, contentControls, false, fmt.Errorf("anthropic: messages[%d]: %w", i, errPerMessageControls)
				}
				if reduction.EmptyContent == 0 {
					firstCarrier = i
				}
				reduction.EmptyContent++
				if facts.perTurnEffort {
					reduction.PerTurnEffort++
					reduction.perTurnEffortDropped = reduction.perTurnEffortDropped || facts.knownPerTurnEffort
				}
				if facts.otherFields {
					reduction.MessageFields++
				}
				complete = false
				continue
			}
			return nil, nil, reduction, contentControls, false, fmt.Errorf("anthropic: messages[%d]: %w", i, err)
		}
		if group[0].MessageEnvelope.Role == aipapi.RoleSystem && facts.declaresAny() {
			if rejectControls {
				return nil, nil, reduction, contentControls, false, fmt.Errorf("anthropic: messages[%d]: %w", i, errPerMessageControls)
			}
			if facts.perTurnEffort {
				contentControls.PerTurnEffort++
				contentControls.perTurnEffortDropped = contentControls.perTurnEffortDropped || facts.knownPerTurnEffort
			}
			if facts.otherFields {
				contentControls.MessageFields++
				contentControls.clearAtDropped = contentControls.clearAtDropped || facts.clearAtEligible
			}
		}
		unavailable := false
		for _, item := range group {
			if item.ToolCall != nil {
				unavailable = unavailable || seenCalls[item.ToolCall.CallID] != 0
				seenCalls[item.ToolCall.CallID]++
			}
			if item.ToolResult != nil {
				unavailable = unavailable || seenCalls[item.ToolResult.CallID] != 1
			}
		}
		if unavailable {
			complete = false
			for j := range group {
				group[j].MessageEnvelope.ToolCorrelationUnavailable = true
			}
		}
		messageIndex[i] = messages
		messages++
		out = append(out, group...)
	}
	if len(out) == 0 {
		return nil, nil, reduction, contentControls, false, fmt.Errorf("anthropic: messages[%d]: %w", firstCarrier, errEmptyContentBlocks)
	}
	return out, messageIndex, reduction, contentControls, complete, nil
}

func parseAnthropicItemMessage(raw jsoncodec.RawMessage, source int) ([]aipapi.Item, inlineSystemControlFacts, error) {
	var wire struct {
		Role    string               `json:"role"`
		Content jsoncodec.RawMessage `json:"content"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &wire); err != nil {
		return nil, inlineSystemControlFacts{}, err
	}
	role, err := mapAnthropicRole(wire.Role)
	if err != nil {
		return nil, inlineSystemControlFacts{}, err
	}
	items, err := parseAnthropicItemContent(wire.Content, role)
	if err != nil {
		if role == aipapi.RoleSystem && errors.Is(err, errEmptyContentBlocks) {
			facts, ferr := emptySystemCarrierDeclaredFacts(raw)
			if ferr != nil {
				return nil, inlineSystemControlFacts{}, ferr
			}
			return nil, facts, errEmptySystemCarrier
		}
		return nil, inlineSystemControlFacts{}, err
	}
	var facts inlineSystemControlFacts
	if role == aipapi.RoleSystem {
		facts = declaredInlineSystemControls(raw)
	}
	groupHash := aipapi.GroupIDHash128(raw)
	var groupBuf [53]byte
	copy(groupBuf[:], "anthropic-message-v2:")
	hex.Encode(groupBuf[21:], groupHash[:])
	groupID := string(groupBuf[:])
	for i := range items {
		var idBuf [48]byte
		id := strconv.AppendInt(append(idBuf[:0], "anthropic-item-"...), int64(source), 10)
		id = append(id, '-')
		id = strconv.AppendInt(id, int64(i), 10)
		items[i].ID = string(id)
		items[i].Status = aipapi.ItemStatusCompleted
		items[i].MessageEnvelope = &aipapi.MessageEnvelope{GroupID: groupID, Index: i, Count: len(items), Origin: aipapi.MessageOriginMessages, Role: role}
	}
	return items, facts, nil
}

func parseAnthropicItemContent(raw jsoncodec.RawMessage, role aipapi.Role) ([]aipapi.Item, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, errors.New("anthropic: message content is required")
	}
	if text, ok := jsonshape.PlainJSONString(raw); ok {
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("anthropic: empty text content")
		}
		return []aipapi.Item{anthropicContentItem(role, []aipapi.Part{aipapi.TextPart(text)})}, nil
	}
	var text string
	if err := jsoncodec.UnmarshalValidated(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("anthropic: empty text content")
		}
		return []aipapi.Item{anthropicContentItem(role, []aipapi.Part{aipapi.TextPart(text)})}, nil
	}
	var blocks []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &blocks); err != nil {
		return nil, fmt.Errorf("anthropic: content: %w", err)
	}
	if err := frontendlimits.Count("content", len(blocks), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	var items []aipapi.Item
	var parts []aipapi.Part
	flush := func() {
		if len(parts) != 0 {
			items = append(items, anthropicContentItem(role, parts))
			parts = nil
		}
	}
	for i, block := range blocks {
		var probe struct {
			Type string `json:"type"`
		}
		if err := jsoncodec.UnmarshalValidated(block, &probe); err != nil {
			return nil, fmt.Errorf("anthropic: content[%d]: %w", i, err)
		}
		var item aipapi.Item
		var err error
		switch probe.Type {
		case "tool_use":
			flush()
			item.Kind = aipapi.ItemKindToolCall
			item.ToolCall, err = parseToolUseItem(block)
		case "tool_result":
			flush()
			item.Kind = aipapi.ItemKindToolResult
			item.ToolResult, err = parseToolResultItem(block)
		default:
			var part aipapi.Part
			part, err = parseContentBlock(block)
			if part.Kind == aipapi.PartReasoning && role != aipapi.RoleAssistant {
				return nil, fmt.Errorf("anthropic: content[%d]: reasoning parts are only allowed on assistant messages", i)
			}
			parts = append(parts, part)
		}
		if err != nil {
			return nil, fmt.Errorf("anthropic: content[%d]: %w", i, err)
		}
		if item.Kind != "" {
			items = append(items, item)
		}
	}
	flush()
	if len(items) == 0 {
		return nil, errEmptyContentBlocks
	}
	return items, nil
}

func anthropicContentItem(role aipapi.Role, parts []aipapi.Part) aipapi.Item {
	content := make([]aipapi.ContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case aipapi.PartText:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text, TextBlob: part.TextBlob})
		case aipapi.PartReasoning:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: part.Reasoning})
		case aipapi.PartImageRef:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: part.ImageRef, ImageMIME: part.ImageMIME})
		case aipapi.PartFileRef:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: part.FileRef, FileMIME: part.FileMIME, FileName: part.FileName})
		}
	}
	return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: role, Content: content}
}

func parseToolUseItem(raw jsoncodec.RawMessage) (*aipapi.ToolCallItem, error) {
	var wire struct {
		ID    string               `json:"id"`
		Name  string               `json:"name"`
		Input jsoncodec.RawMessage `json:"input"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &wire); err != nil {
		return nil, err
	}
	if strings.TrimSpace(wire.ID) == "" {
		return nil, errors.New("anthropic: tool_use requires id")
	}
	if strings.TrimSpace(wire.Name) == "" {
		return nil, errors.New("anthropic: tool_use requires name")
	}
	input := wire.Input
	if len(input) == 0 {
		input = jsoncodec.RawMessage("{}")
	}
	if err := frontendlimits.Bytes("tool_use.input", len(input), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, err
	}
	return &aipapi.ToolCallItem{CallID: wire.ID, Name: wire.Name, Arguments: string(input)}, nil
}

func parseToolResultItem(raw jsoncodec.RawMessage) (*aipapi.ToolResultItem, error) {
	var wire struct {
		ToolUseID string               `json:"tool_use_id"`
		Content   jsoncodec.RawMessage `json:"content"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &wire); err != nil {
		return nil, err
	}
	if strings.TrimSpace(wire.ToolUseID) == "" {
		return nil, errors.New("anthropic: tool_result requires tool_use_id")
	}
	result := &aipapi.ToolResultItem{CallID: wire.ToolUseID}
	if jsonpresence.IsPresentNonNullJSON(wire.Content) {
		if err := frontendlimits.Bytes("tool_result.content", len(wire.Content), frontendlimits.MaxRawJSONPayload); err != nil {
			return nil, err
		}
		if err := jsoncodec.UnmarshalValidated(wire.Content, &result.Output); err != nil {
			var blocks []jsoncodec.RawMessage
			if err := jsoncodec.UnmarshalValidated(wire.Content, &blocks); err == nil {
				var text strings.Builder
				for _, block := range blocks {
					var part struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}
					if err := jsoncodec.UnmarshalValidated(block, &part); err == nil && part.Type == "text" {
						text.WriteString(part.Text)
					}
				}
				result.Output = text.String()
			}
		}
	}
	return result, nil
}
