package openresponses

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Standard item type discriminators in official OpenResponses 2026-04-24.
var standardItemTypes = map[string]bool{
	"message":              true,
	"item_reference":       true,
	"function_call":        true,
	"function_call_output": true,
	"function_output":      true,
	"reasoning":            true,
	"compaction":           true,
}

// DecodeReplayItem decodes one item from a client-replayed history and applies
// the proxy's own output normalization. A tool-only turn can announce an
// assistant message item before the model emits its tool call, so the proxy's
// completed output may contain an assistant message whose only content is an
// empty text part. Replaying that output unchanged must not fail canonical
// validation: empty text parts are omitted, and an assistant message left with
// no content is dropped entirely. Nonempty content, every non-text part, and
// every non-assistant message are preserved in order and stay subject to
// canonical validation.
func DecodeReplayItem(w WireItem, limits Limits) (aipapi.Item, bool, error) {
	item, err := DecodeItem(w, limits)
	if err != nil {
		return aipapi.Item{}, false, err
	}
	if item.Kind != aipapi.ItemKindMessage || item.Role != aipapi.RoleAssistant || item.Phase != "" {
		return item, true, nil
	}
	if len(item.Content) == 0 {
		return aipapi.Item{}, false, nil
	}
	kept := item.Content[:0]
	for _, part := range item.Content {
		if part.Kind == aipapi.ContentPartText && part.Text == "" {
			continue
		}
		kept = append(kept, part)
	}
	if len(kept) == 0 {
		return aipapi.Item{}, false, nil
	}
	item.Content = kept
	return item, true, nil
}

// DecodeItem converts a WireItem into a canonical aipapi.Item under the
// caller-provided operational limits.
func DecodeItem(wire WireItem, limits Limits) (aipapi.Item, error) {
	if limits == (Limits{}) {
		limits = DefaultLimits()
	}
	if wire.Type == "" {
		return aipapi.Item{}, fmt.Errorf("%w: item missing type discriminator", ErrDecodeFailed)
	}
	if wire.Type == "item_reference" {
		if err := ValidateContinuationRef(wire.ID, limits); err != nil {
			return aipapi.Item{}, err
		}
	}

	// Validate discriminator
	if !standardItemTypes[wire.Type] {
		if !isPrefixedType(wire.Type) {
			return aipapi.Item{}, fmt.Errorf("%w: %q", ErrUnknownDiscriminator, wire.Type)
		}
		// Treat non-standard vendor-prefixed discriminator as Extension item
		status := aipapi.ItemStatus(wire.Status)
		if status == "received" {
			status = aipapi.ItemStatusCompleted
		}
		if err := ValidateOpaquePayloadSize(len(wire.Data), limits); err != nil {
			return aipapi.Item{}, err
		}
		return aipapi.Item{
			Kind:   aipapi.ItemKindExtension,
			ID:     wire.ID,
			Status: status,
			Extension: &aipapi.OpaqueExtension{
				Namespace:   wire.Namespace,
				Type:        wire.Type,
				Implementor: wire.Implementor,
				Direction:   wire.Direction,
				Data:        cloneBytes(wire.Data),
			},
		}, nil
	}

	status := aipapi.ItemStatus(wire.Status)
	if status == "received" {
		status = aipapi.ItemStatusCompleted
	}

	item := aipapi.Item{
		ID:     wire.ID,
		Status: status,
	}

	switch wire.Type {
	case "message":
		item.Kind = aipapi.ItemKindMessage
		item.Role = aipapi.Role(wire.Role)
		item.Phase = aipapi.AssistantPhase(wire.Phase)

		if jsonpresence.IsPresentNonNullJSON(wire.Content) {
			parts, err := decodeContentParts(wire.Content)
			if err != nil {
				return aipapi.Item{}, err
			}
			item.Content = parts
		}

	case "item_reference":
		item.Kind = aipapi.ItemKindItemReference
		item.Reference = &aipapi.ItemReference{
			ID: wire.ID,
		}

	case "function_call":
		item.Kind = aipapi.ItemKindToolCall
		callID := wire.CallID
		if callID == "" {
			callID = wire.ID
		}
		var arguments string
		if len(wire.Arguments) > 0 {
			if !utf8.Valid(wire.Arguments) {
				return aipapi.Item{}, fmt.Errorf("%w: function_call arguments contain invalid UTF-8", ErrDecodeFailed)
			}
			if err := jsoncodec.Unmarshal(wire.Arguments, &arguments); err != nil {
				return aipapi.Item{}, fmt.Errorf("%w: function_call arguments must be a string: %v", ErrDecodeFailed, err)
			}
		}
		item.ToolCall = &aipapi.ToolCallItem{
			CallID: callID, Name: wire.Name, Arguments: arguments,
		}

	case "function_call_output", "function_output":
		item.Kind = aipapi.ItemKindToolResult
		callID := wire.CallID
		if callID == "" {
			callID = wire.ID
		}

		tr := &aipapi.ToolResultItem{
			CallID: callID,
			Name:   wire.Name,
		}

		if len(bytes.TrimSpace(wire.Output)) > 0 && jsonpresence.IsJSONNull(bytes.TrimSpace(wire.Output)) {
			return aipapi.Item{}, fmt.Errorf("%w: tool_result output cannot be null", ErrDecodeFailed)
		}
		if jsonpresence.IsPresentNonNullJSON(wire.Output) {
			trimmed := bytes.TrimSpace(wire.Output)
			if len(trimmed) > 0 && trimmed[0] == '"' {
				var outStr string
				if err := jsoncodec.UnmarshalValidated(trimmed, &outStr); err == nil {
					tr.Output = outStr
				} else {
					// A malformed JSON string is not raw text. Reject it rather than
					// persisting syntax quotes or an injected structural payload.
					return aipapi.Item{}, fmt.Errorf("%w: tool_result output must be a valid string", ErrDecodeFailed)
				}
			} else if len(trimmed) > 0 && trimmed[0] == '[' {
				parts, err := decodeContentParts(wire.Output)
				if err != nil {
					return aipapi.Item{}, fmt.Errorf("tool_result parts: %w", err)
				}
				tr.Parts = parts
			} else {
				if jsoncodec.Valid(trimmed) {
					return aipapi.Item{}, fmt.Errorf("%w: tool_result output cannot be a non-string JSON primitive", ErrDecodeFailed)
				}
				if len(trimmed) > 0 && trimmed[0] == '{' {
					return aipapi.Item{}, fmt.Errorf("%w: tool_result output object is not a string or content array", ErrDecodeFailed)
				}
				tr.Output = string(trimmed)
			}
		}
		item.ToolResult = tr

	case "reasoning":
		item.Kind = aipapi.ItemKindReasoning
		rItem := &aipapi.ReasoningItem{
			Reasoning: &aipapi.ReasoningPart{
				ID:      wire.ID,
				Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
				Status:  status,
			},
		}

		if len(bytes.TrimSpace(wire.Reasoning)) > 0 && jsonpresence.IsJSONNull(bytes.TrimSpace(wire.Reasoning)) {
			return aipapi.Item{}, fmt.Errorf("%w: reasoning cannot be null", ErrDecodeFailed)
		}
		if wire.Signature != "" {
			rItem.Reasoning.Signature = wire.Signature
		}
		if jsonpresence.IsPresentNonNullJSON(wire.Opaque) {
			rItem.Reasoning.Opaque = cloneBytes(wire.Opaque)
		}
		if len(wire.Summary) > 0 {
			rItem.Reasoning.Summary = cloneBytes(wire.Summary)
			rItem.Reasoning.SummaryPresent = wire.SummaryPresent || jsonpresence.IsPresentNonNullJSON(wire.Summary)
		}
		if len(wire.Content) > 0 {
			rItem.Reasoning.Content = cloneBytes(wire.Content)
			rItem.Reasoning.ContentPresent = wire.ContentPresent || jsonpresence.IsPresentNonNullJSON(wire.Content)
		}
		if wire.ReasoningEncryptedContentPresent {
			rItem.Reasoning.EncryptedContentPresent = true
			rItem.Reasoning.EncryptedContent = cloneBytes(wire.ReasoningEncryptedContent)
		}
		if jsonpresence.IsPresentNonNullJSON(wire.Reasoning) {
			// A hybrid item whose legacy reasoning plaintext diverges
			// from its official summary/content plaintext has two
			// independent plaintext sources; downstream dialect bridges
			// can cross only one, so the other would be silently dropped.
			// Fail closed at decode instead. Derived-equal dual carriers
			// (the encoder emits the derived Text beside the exact
			// carriers) and empty legacy placeholders carry no divergent
			// plaintext and decode normally.
			text, signature, opaque, err := decodeReasoningPayload(wire.Reasoning)
			if err != nil {
				return aipapi.Item{}, err
			}
			if hybridReasoningDiverges(text, wire.Summary, wire.Content) {
				return aipapi.Item{}, fmt.Errorf("%w: reasoning legacy text diverges from official summary/content", ErrDecodeFailed)
			}
			rItem.Reasoning.Text = text
			if signature != "" {
				rItem.Reasoning.Signature = signature
			}
			if len(opaque) > 0 {
				rItem.Reasoning.Opaque = opaque
			}
		} else if len(bytes.TrimSpace(wire.Content)) > 0 && jsonpresence.IsJSONNull(bytes.TrimSpace(wire.Content)) {
			return aipapi.Item{}, fmt.Errorf("%w: reasoning content cannot be null", ErrDecodeFailed)
		} else if jsonpresence.IsPresentNonNullJSON(wire.Content) {
			trimmed := bytes.TrimSpace(wire.Content)
			if len(trimmed) > 0 && trimmed[0] == '"' {
				var cStr string
				if err := jsoncodec.UnmarshalValidated(trimmed, &cStr); err != nil {
					return aipapi.Item{}, fmt.Errorf("%w: reasoning content is not a string union", ErrDecodeFailed)
				}
				rItem.Reasoning.Text = cStr
			} else if len(trimmed) > 0 && trimmed[0] == '[' {
				parts, err := decodeContentParts(wire.Content)
				if err != nil {
					return aipapi.Item{}, fmt.Errorf("%w: reasoning content: %v", ErrDecodeFailed, err)
				}
				var sb strings.Builder
				for _, p := range parts {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(p.Text)
				}
				rItem.Reasoning.Text = sb.String()
			} else {
				if jsoncodec.Valid(trimmed) {
					return aipapi.Item{}, fmt.Errorf("%w: reasoning content cannot be a non-string JSON primitive", ErrDecodeFailed)
				}
				return aipapi.Item{}, fmt.Errorf("%w: reasoning content must be a string or content array", ErrDecodeFailed)
			}
		}
		item.Reasoning = rItem

	case "compaction":
		if err := ValidateOpaquePayloadSize(len(wire.Opaque), limits); err != nil {
			return aipapi.Item{}, err
		}
		if len(wire.EncryptedContent) > aipapi.MaxCompactionEncryptedContentBytes {
			return aipapi.Item{}, fmt.Errorf("%w: compaction encrypted_content exceeds %d bytes", ErrDecodeFailed, aipapi.MaxCompactionEncryptedContentBytes)
		}
		item.Kind = aipapi.ItemKindCompaction
		item.Compaction = &aipapi.CompactionItem{
			EncapsulatedID:   wire.EncapsulatedID,
			Dialect:          wire.Dialect,
			Implementor:      wire.Implementor,
			EncryptedContent: wire.EncryptedContent,
			Opaque:           cloneBytes(wire.Opaque),
		}
	}

	return item, nil
}

func hybridReasoningDiverges(legacyText string, summary, content []byte) bool {
	if !officialCarrierCarries(summary) && !officialCarrierCarries(content) {
		return false
	}
	legacy := compactWhitespace(legacyText)
	if legacy == "" {
		return false
	}
	if text, ok := reasoningCarrierText(summary, true); ok && compactWhitespace(text) == legacy {
		return false
	}
	if text, ok := reasoningCarrierText(content, false); ok && compactWhitespace(text) == legacy {
		return false
	}
	return true
}

func officialCarrierCarries(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !jsonpresence.IsJSONNull(trimmed) && !isEmptyJSONArray(trimmed) && !bytes.Equal(trimmed, []byte(`""`))
}

func isEmptyJSONArray(trimmed []byte) bool {
	return len(trimmed) >= 2 && trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']' && len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0
}

func reasoningCarrierText(raw []byte, summary bool) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || jsonpresence.IsJSONNull(trimmed) {
		return "", true
	}
	if trimmed[0] == '"' {
		var text string
		if err := jsoncodec.UnmarshalValidated(trimmed, &text); err != nil {
			return "", false
		}
		return text, true
	}
	var parts []WireContentPart
	if err := jsoncodec.UnmarshalValidated(trimmed, &parts); err != nil {
		return "", false
	}
	var sb strings.Builder
	for _, part := range parts {
		keep := false
		switch t := strings.TrimSpace(part.Type); t {
		case "":
			keep = true
		case "summary_text":
			keep = summary
		case "reasoning_text", "output_text", "input_text", "text":
			keep = !summary
		}
		if keep {
			sb.WriteString(part.Text)
		}
	}
	return sb.String(), true
}

func compactWhitespace(text string) string {
	var sb strings.Builder
	sb.Grow(len(text))
	for _, r := range text {
		if !unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func decodeReasoningPayload(raw []byte) (text, signature string, opaque jsoncodec.RawMessage, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		if err := jsoncodec.UnmarshalValidated(trimmed, &text); err != nil {
			return "", "", nil, fmt.Errorf("%w: reasoning must be a valid string", ErrDecodeFailed)
		}
		return text, "", nil, nil
	}
	var obj struct {
		Text      string               `json:"text"`
		Signature string               `json:"signature"`
		Opaque    jsoncodec.RawMessage `json:"opaque"`
		Summary   []WireContentPart    `json:"summary"`
		Content   []WireContentPart    `json:"content"`
		Encrypted string               `json:"encrypted_content"`
	}
	if !jsoncodec.Valid(trimmed) {
		// Older OpenResponses adapters carried plain reasoning text in the raw
		// field. Preserve that established compatibility form.
		return string(trimmed), "", nil, nil
	}
	if err := jsoncodec.UnmarshalValidated(trimmed, &obj); err != nil {
		return "", "", nil, fmt.Errorf("%w: reasoning must be a valid string or object", ErrDecodeFailed)
	}
	text, signature, opaque = obj.Text, obj.Signature, cloneBytes(obj.Opaque)
	for _, part := range append(obj.Summary, obj.Content...) {
		if part.Text == "" {
			continue
		}
		if text != "" {
			text += "\n"
		}
		text += part.Text
	}
	if len(opaque) == 0 && obj.Encrypted != "" {
		opaque, _ = jsoncodec.Marshal(obj.Encrypted)
	}
	return text, signature, opaque, nil
}
