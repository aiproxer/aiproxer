package openailegacy

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func chatPrefixCompatible(prefix *prefixreuse.VerifiedPrefix) bool {
	if prefix == nil || !prefix.Present || len(prefix.Items) == 0 {
		return false
	}
	for _, item := range prefix.Items {
		switch item.Outcome {
		case prefixreuse.DecodedItems, prefixreuse.OmittedEmptyAssistant, prefixreuse.OmittedMalformedHistory:
		default:
			return false
		}
	}
	return true
}

func parseChatItems(raw []jsoncodec.RawMessage, prefix *prefixreuse.VerifiedPrefix) ([]aipapi.Item, []prefixreuse.DecodedItem, bool, error) {
	out := make([]aipapi.Item, 0, len(raw))
	var recorded []prefixreuse.DecodedItem
	start := 0
	complete := true
	seenCalls := make(map[string]int)
	observe := func(group []aipapi.Item) []aipapi.Item {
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
		if unavailable && len(group) > 0 && !group[0].MessageEnvelope.ToolCorrelationUnavailable {
			group = aipapi.CloneCall(aipapi.Call{Items: group}).Items
			for i := range group {
				group[i].MessageEnvelope.ToolCorrelationUnavailable = true
			}
		}
		return group
	}
	if prefix != nil {
		recorded = make([]prefixreuse.DecodedItem, len(raw))
		if chatPrefixCompatible(prefix) && prefix.SourceCount == len(raw) && len(prefix.Items) <= len(raw) {
			start = len(prefix.Items)
			copy(recorded, prefix.Items)
			for _, item := range prefix.Items {
				out = append(out, observe(item.Items)...)
				complete = complete && chatSourceCoverageComplete(item.Items)
			}
		}
	}
	for i := start; i < len(raw); i++ {
		group, err := parseChatMessageItems(raw[i], i)
		record := prefixreuse.DecodedItem{SourceIndex: i, Outcome: prefixreuse.DecodedItems}
		switch {
		case err == nil:
			group = observe(group)
			record.Items = group
			out = append(out, group...)
			complete = complete && chatSourceCoverageComplete(group)
		case errors.Is(err, errEmptyAssistantMessage):
			record.Outcome = prefixreuse.OmittedEmptyAssistant
			complete = false
		case errors.Is(err, errSkipMalformedHistory):
			record.Outcome = prefixreuse.OmittedMalformedHistory
			complete = false
		default:
			return nil, nil, false, fmt.Errorf("openailegacy: messages[%d]: %w", i, err)
		}
		if recorded != nil {
			recorded[i] = record
		}
	}
	return out, recorded, complete, nil
}

func chatSourceCoverageComplete(group []aipapi.Item) bool {
	if len(group) == 0 {
		return false
	}
	for _, item := range group {
		if item.MessageEnvelope != nil && item.MessageEnvelope.ToolCorrelationUnavailable {
			return false
		}
	}
	return true
}

func parseChatMessageItems(raw jsoncodec.RawMessage, source int) ([]aipapi.Item, error) {
	var wire struct {
		Role             string               `json:"role"`
		Name             jsoncodec.RawMessage `json:"name"`
		Content          jsoncodec.RawMessage `json:"content"`
		Refusal          jsoncodec.RawMessage `json:"refusal"`
		ToolCallID       string               `json:"tool_call_id"`
		ToolCalls        jsoncodec.RawMessage `json:"tool_calls"`
		FunctionCall     jsoncodec.RawMessage `json:"function_call"`
		ReasoningContent *string              `json:"reasoning_content"`
		Reasoning        *string              `json:"reasoning"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &wire); err != nil {
		return nil, fmt.Errorf("openailegacy: message json: %w", err)
	}
	role, err := mapRole(wire.Role)
	if err != nil {
		return nil, fmt.Errorf("openailegacy: role: %w", err)
	}
	name, err := decodeParticipantName(raw, wire.Name)
	if err != nil {
		return nil, err
	}
	if name != nil && strings.EqualFold(strings.TrimSpace(wire.Role), "developer") {
		role = aipapi.RoleDeveloper
	}
	if role != aipapi.RoleAssistant && jsonpresence.IsPresentNonNullJSON(wire.Refusal) {
		return nil, frontendpipe.DecodeFieldError("refusal is only supported on assistant messages")
	}
	var items []aipapi.Item
	correlationUnavailable := false
	switch role {
	case aipapi.RoleTool:
		if strings.TrimSpace(wire.ToolCallID) == "" {
			return nil, errSkipMalformedHistory
		}
		if _, err := parseToolMessageContent(wire.Content); err != nil {
			return nil, fmt.Errorf("openailegacy: tool message content: %w", err)
		}
		items = []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: strings.TrimSpace(wire.ToolCallID), Output: string(wire.Content), RawOutput: true}}}
	case aipapi.RoleAssistant:
		refusal, err := topLevelAssistantRefusal(wire.Refusal, wire.Content)
		if err != nil {
			return nil, err
		}
		parts, err := parseAssistantMessageContent(wire.Content, wire.ReasoningContent, wire.Reasoning, refusal)
		if err != nil {
			return nil, err
		}
		if len(parts) != 0 {
			items = append(items, chatContentItem(role, parts))
		}
		if jsonpresence.IsPresentNonNullJSON(wire.ToolCalls) {
			if err := frontendlimits.Bytes("tool_calls", len(wire.ToolCalls), frontendlimits.MaxRawJSONPayload); err != nil {
				return nil, err
			}
			var calls []jsoncodec.RawMessage
			if err := jsoncodec.UnmarshalValidated(wire.ToolCalls, &calls); err != nil {
				return nil, fmt.Errorf("openailegacy: tool_calls: %w", err)
			}
			for _, rawCall := range calls {
				call, err := parseChatToolCall(rawCall, false, source)
				if errors.Is(err, errSkipMalformedHistory) {
					correlationUnavailable = true
					continue
				}
				if err != nil {
					return nil, err
				}
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: call})
			}
		}
		if jsonpresence.IsPresentNonNullJSON(wire.FunctionCall) {
			if err := frontendlimits.Bytes("function_call", len(wire.FunctionCall), frontendlimits.MaxRawJSONPayload); err != nil {
				return nil, err
			}
			call, err := parseChatToolCall(wire.FunctionCall, true, source)
			if err != nil && !errors.Is(err, errSkipMalformedHistory) {
				return nil, err
			}
			if call != nil {
				correlationUnavailable = true
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: call})
			}
		}
		if len(items) == 0 {
			return nil, errEmptyAssistantMessage
		}
	default:
		parts, err := parseChatContent(wire.Content)
		if err != nil {
			return nil, fmt.Errorf("openailegacy: message content: %w", err)
		}
		if hasRefusal(parts) {
			return nil, frontendpipe.DecodeFieldError("content.refusal is only supported on assistant messages")
		}
		items = []aipapi.Item{chatContentItem(role, parts)}
	}
	groupID := fmt.Sprintf("chat-message-v1:%x", sha256.Sum256(raw))
	for i := range items {
		items[i].ID = fmt.Sprintf("chat-item-%d-%d", source, i)
		items[i].Status = aipapi.ItemStatusCompleted
		items[i].MessageEnvelope = &aipapi.MessageEnvelope{GroupID: groupID, Index: i, Count: len(items), Origin: aipapi.MessageOriginMessages, Role: role, Name: name, ToolCorrelationUnavailable: correlationUnavailable}
	}
	return items, nil
}

func chatContentItem(role aipapi.Role, parts []aipapi.Part) aipapi.Item {
	content := make([]aipapi.ContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case aipapi.PartText:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text, TextBlob: part.TextBlob})
		case aipapi.PartRefusal:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: part.Text, RefusalBlob: part.TextBlob, ChatRefusalContent: part.ChatRefusalContent})
		case aipapi.PartReasoning:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: part.Reasoning})
		case aipapi.PartImageRef:
			var annotation *aipapi.AnnotationPart
			if len(part.Content) > 0 {
				annotation = &aipapi.AnnotationPart{Type: "image_detail", Data: part.Content}
			}
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: part.ImageRef, ImageMIME: part.ImageMIME, Annotation: annotation})
		case aipapi.PartFileRef:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: part.FileRef, FileMIME: part.FileMIME, FileName: part.FileName})
		}
	}
	return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: role, Content: content}
}

func parseAssistantMessageContent(content jsoncodec.RawMessage, reasoningContent, reasoningAlias *string, refusal *aipapi.Part) ([]aipapi.Part, error) {
	var parts []aipapi.Part
	reasoningText, _ := chatAssistantReasoningText(reasoningContent, reasoningAlias)
	if reasoningText != "" {
		if err := frontendlimits.StringBytes("reasoning", reasoningText, aipapi.MaxReasoningTextBytes); err != nil {
			return nil, err
		}
		parts = append(parts, aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: reasoningText}})
	}
	if jsonpresence.IsPresentNonNullJSON(content) {
		cp, err := parseAssistantContent(content, refusal)
		if err != nil && !errors.Is(err, errEmptyChatContent) {
			return nil, fmt.Errorf("openailegacy: assistant content: %w", err)
		}
		parts = append(parts, cp...)
	}
	if refusal != nil {
		parts = append(parts, *refusal)
	}
	return parts, nil
}

func chatAssistantReasoningText(reasoningContent, reasoningAlias *string) (text string, officialPresent bool) {
	if reasoningContent != nil {
		return *reasoningContent, true
	}
	if reasoningAlias != nil {
		return *reasoningAlias, false
	}
	return "", false
}

func parseChatToolCall(raw jsoncodec.RawMessage, deprecated bool, source int) (*aipapi.ToolCallItem, error) {
	var function struct {
		ID        string               `json:"id"`
		Name      string               `json:"name"`
		Arguments jsoncodec.RawMessage `json:"arguments"`
	}
	id := ""
	if deprecated {
		if err := jsoncodec.UnmarshalValidated(raw, &function); err != nil {
			return nil, fmt.Errorf("openailegacy: function_call: %w", err)
		}
		id = strings.TrimSpace(function.ID)
		if id == "" {
			id = fmt.Sprintf("chat-function-%d", source)
		}
	} else {
		var wire struct {
			ID       string               `json:"id"`
			Function jsoncodec.RawMessage `json:"function"`
		}
		if err := jsoncodec.UnmarshalValidated(raw, &wire); err != nil {
			return nil, fmt.Errorf("openailegacy: tool_calls entry: %w", err)
		}
		id = strings.TrimSpace(wire.ID)
		if len(wire.Function) > 0 {
			if err := jsoncodec.UnmarshalValidated(wire.Function, &function); err != nil {
				return nil, fmt.Errorf("openailegacy: tool_calls function: %w", err)
			}
		}
	}
	name := strings.TrimSpace(function.Name)
	if id == "" || name == "" {
		if deprecated {
			return nil, errors.New("openailegacy: assistant function_call requires name")
		}
		return nil, errSkipMalformedHistory
	}
	arguments := "{}"
	if jsonpresence.IsPresentNonNullJSON(function.Arguments) {
		if function.Arguments[0] == '"' {
			if err := jsoncodec.UnmarshalValidated(function.Arguments, &arguments); err != nil {
				return nil, fmt.Errorf("openailegacy: function arguments: %w", err)
			}
		} else {
			arguments = string(function.Arguments)
		}
	}
	return &aipapi.ToolCallItem{CallID: id, Name: name, Arguments: arguments}, nil
}
