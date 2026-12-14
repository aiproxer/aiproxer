package openresponses

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func encodeRequestParam(call aipapi.Call, includeReasoning bool, measureItem func(encoded []byte) error) (map[string]jsoncodec.RawMessage, error) {
	var instructions *string
	items := call.Items
	if call.HasItemAuthority() {
		if len(call.Instructions) == 1 && call.Instructions[0].Role == aipapi.RoleSystem &&
			call.Instructions[0].Name == nil && len(call.Instructions[0].Parts) == 1 &&
			call.Instructions[0].Parts[0].Kind == aipapi.PartText {
			text := call.Instructions[0].Parts[0].Text
			instructions = &text
		} else if len(call.Instructions) > 0 {
			if err := validateInstructionsRepresentable(call); err != nil {
				return nil, err
			}
			items = aipapi.NormalizedItems(call)
		}
	} else {
		// Legacy-authority input reaches the item wire through the checked
		// projection, so both authorities encode the same items. Instruction
		// representability rejections are preserved from the established
		// encoder contract before projection runs.
		if err := validateInstructionsRepresentable(call); err != nil {
			return nil, err
		}
		projected, err := legacyItemsForEncode(call)
		if err != nil {
			return nil, err
		}
		items = projected
	}

	var wireItems []WireItem
	for i, item := range items {
		expanded, err := ExpandMessageReasoningParts(item)
		if err != nil {
			return nil, fmt.Errorf("encode item[%d]: %w", i, err)
		}
		for _, exp := range expanded {
			if exp.Kind == aipapi.ItemKindReasoning && exp.Reasoning != nil && isEnvelopeOnlyResponsesPart(exp.Reasoning.Reasoning) {
				return nil, fmt.Errorf("encode item[%d]: %w: responses reasoning envelope without canonical carriers", i, ErrEncodeFailed)
			}
			wItem, err := EncodeItem(exp)
			if err != nil {
				return nil, fmt.Errorf("encode item[%d]: %w", i, err)
			}
			if measureItem != nil {
				encoded, err := jsoncodec.Marshal(wItem)
				if err != nil {
					return nil, fmt.Errorf("encode item[%d]: %w", i, err)
				}
				if err := measureItem(encoded); err != nil {
					return nil, fmt.Errorf("encode item[%d]: %w", i, err)
				}
			}
			wireItems = append(wireItems, wItem)
		}
	}

	inputBytes, err := jsoncodec.Marshal(ensureNonNilSlice(wireItems))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to marshal input items: %v", ErrEncodeFailed, err)
	}

	wireTools := encodeTools(call.Tools)

	toolChoiceBytes, err := encodeToolChoice(call.ToolChoice)
	if err != nil {
		return nil, err
	}

	textBytes, err := encodeTextFormat(call.Options.ResponseMIMEType)
	if err != nil {
		return nil, err
	}

	var reasoningBytes jsoncodec.RawMessage
	if includeReasoning {
		reasoningBytes, err = encodeReasoningEffort(call.Options.ReasoningEffort)
		if err != nil {
			return nil, err
		}
	}

	param := WireResponseParam{
		Input:             inputBytes,
		Instructions:      instructions,
		Tools:             wireTools,
		ToolChoice:        toolChoiceBytes,
		Temperature:       call.Options.Temperature,
		TopP:              call.Options.TopP,
		MaxOutputTokens:   call.Options.MaxOutputTokens,
		ParallelToolCalls: call.Options.ParallelToolCalls,
		Text:              textBytes,
		Reasoning:         reasoningBytes,
	}

	// Forward the frontend-captured client include list so the upstream
	// returns requested extras such as reasoning.encrypted_content (#2886).
	include, err := openrouterwire.IncludeValues(call.Extensions)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid include", ErrEncodeFailed)
	}
	param.Include = include

	if value, err := call.PromptCacheKeyValue(); err != nil {
		return nil, fmt.Errorf("%w: prompt cache key: %v", ErrEncodeFailed, err)
	} else if value != "" {
		v := value
		param.PromptCacheKey = &v
	}

	rawMap := make(map[string]jsoncodec.RawMessage)
	paramBytes, err := jsoncodec.Marshal(param)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEncodeFailed, err)
	}
	if err := jsoncodec.Unmarshal(paramBytes, &rawMap); err != nil {
		// Unreachable: paramBytes was produced by json.Marshal(param) above.
		return nil, fmt.Errorf("%w: %v", ErrEncodeFailed, err)
	}
	return rawMap, nil
}

// ExpandMessageReasoningParts splits reasoning content parts out of a
// message item into standalone reasoning items, preserving order. Other
// frontends (notably openai-responses) carry historical reasoning as a
// part inside the assistant message; encoding it as message content
// would flatten it to an empty text part and lose id, summary, and
// encrypted_content (#2886). Message segments emptied by the split are
// omitted, never reordered. Exported so outbound builders can expand
// once and measure exactly the item stream finally encoded.
func ExpandMessageReasoningParts(item aipapi.Item) ([]aipapi.Item, error) {
	if item.Kind != aipapi.ItemKindMessage {
		return []aipapi.Item{item}, nil
	}
	hasReasoning := false
	for _, cp := range item.Content {
		if cp.Kind == aipapi.ContentPartReasoning {
			hasReasoning = true
			break
		}
	}
	if !hasReasoning {
		return []aipapi.Item{item}, nil
	}
	var out []aipapi.Item
	var segment []aipapi.ContentPart
	first := true
	flush := func() {
		if len(segment) == 0 {
			return
		}
		seg := item
		seg.Content = segment
		if !first {
			seg.ID = ""
		}
		first = false
		out = append(out, seg)
		segment = nil
	}
	for _, cp := range item.Content {
		if cp.Kind != aipapi.ContentPartReasoning {
			segment = append(segment, cp)
			continue
		}
		flush()
		reasoningItem, err := reasoningContentPartItem(cp)
		if err != nil {
			return nil, err
		}
		out = append(out, reasoningItem)
	}
	flush()
	return out, nil
}

// isEnvelopeOnlyResponsesPart reports whether a Responses-dialect part
// carries an opaque envelope without any canonical carrier (exact fields,
// identity, text, or signature). Producers guarantee carriers alongside
// any envelope; on the request path such a leftover fails closed before
// upstream I/O instead of leaking the raw envelope onto the wire. The
// streaming state machine does not use this check: mid-stream it passes
// the part through explicitly rather than ending a started response.
func isEnvelopeOnlyResponsesPart(rp *aipapi.ReasoningPart) bool {
	return rp != nil &&
		aipapi.NormalizeReasoningDialect(rp.Dialect) == aipapi.ReasoningDialectOpenAIResponsesItemV1 &&
		len(rp.Opaque) > 0 &&
		!dropsDualCarriedResponsesOpaque(rp)
}

// dropsDualCarriedResponsesOpaque reports whether a Responses-dialect part's
// opaque envelope is only a duplicate projection of its canonical carriers
// (exact fields, identity, text, or signature). Such an envelope must not
// ride onto the OpenResponses wire as an opaque payload. The request encoder
// and the streaming state machine share this rule so both paths agree.
func dropsDualCarriedResponsesOpaque(rp *aipapi.ReasoningPart) bool {
	if rp == nil || aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return false
	}
	return aipapi.ReasoningHasExactResponsesFields(rp) ||
		strings.TrimSpace(rp.ID) != "" || rp.Text != "" || rp.Signature != ""
}

// reasoningContentPartItem converts one canonical reasoning content part
// into a standalone reasoning item. Identity and exact fields are read
// from the canonical ReasoningPart carriers, which producers populate at
// decode time alongside any opaque envelope; this codec never parses a
// sibling protocol's envelope itself. The envelope is dropped once the
// canonical carriers hold the payload (exact fields, identity, text, or
// signature) so it cannot leak as a wire opaque field; parts with no
// canonical carrier and non-Responses dialects keep their opaque payload
// for EncodeItem's canonical opaque path. When the envelope is dropped
// the dialect is relabeled to openresponses.reasoning.v1 (matching the
// state machine trajectory): the part now carries exact fields without
// the Responses envelope that dialect requires for replay.
func reasoningContentPartItem(cp aipapi.ContentPart) (aipapi.Item, error) {
	rp := cp.Reasoning
	if rp == nil {
		return aipapi.Item{}, fmt.Errorf("%w: reasoning content part missing payload", ErrEncodeFailed)
	}
	itemStatus := rp.Status
	if itemStatus == "" {
		itemStatus = aipapi.ItemStatusCompleted
	}
	out := &aipapi.ReasoningPart{
		ID:                      strings.TrimSpace(rp.ID),
		Dialect:                 rp.Dialect,
		Status:                  itemStatus,
		Text:                    rp.Text,
		Signature:               rp.Signature,
		Summary:                 cloneBytes(rp.Summary),
		SummaryPresent:          rp.SummaryPresent,
		Content:                 cloneBytes(rp.Content),
		ContentPresent:          rp.ContentPresent,
		EncryptedContent:        cloneBytes(rp.EncryptedContent),
		EncryptedContentPresent: rp.EncryptedContentPresent,
	}
	item := aipapi.Item{
		Kind:   aipapi.ItemKindReasoning,
		Status: itemStatus,
		ID:     strings.TrimSpace(rp.ID),
	}
	if dropsDualCarriedResponsesOpaque(out) {
		out.Dialect = aipapi.ReasoningDialectOpenResponsesItemV1
	} else if len(rp.Opaque) > 0 {
		out.Opaque = cloneBytes(rp.Opaque)
	}
	item.Reasoning = &aipapi.ReasoningItem{Reasoning: out}
	return item, nil
}

// validateInstructionsRepresentable preserves the encoder's established
// rejections for legacy instruction messages that the wire cannot carry.
func validateInstructionsRepresentable(call aipapi.Call) error {
	for i, msg := range call.Instructions {
		if msg.Name != nil {
			return fmt.Errorf("%w: Instructions[%d].Name is not representable", ErrEncodeFailed, i)
		}
		for j, part := range msg.Parts {
			switch part.Kind {
			case aipapi.PartText:
				continue
			case aipapi.PartImageRef, aipapi.PartFileRef:
				if msg.Role == aipapi.RoleUser {
					continue
				}
			}
			return fmt.Errorf("%w: Instructions[%d].Parts[%d] kind %q is not representable for role %q", ErrEncodeFailed, i, j, part.Kind, msg.Role)
		}
	}
	return nil
}

// legacyItemsForEncode derives the adapter-local ordered view for one wire
// build from a legacy-authority call through checked entry normalization.
// The established projection folded Instructions as leading message items
// with one shared ID sequence; NormalizedItems after normalization
// preserves that item order and renumbering keeps the established wire
// IDs byte-identical for legacy inputs. The view is never retained.
func legacyItemsForEncode(call aipapi.Call) ([]aipapi.Item, error) {
	normalized := call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: project legacy call: %v", ErrEncodeFailed, err)
		}
		adapted.Instructions = normalized.Instructions
		normalized = adapted
	}
	if !normalized.HasItemAuthority() {
		return nil, fmt.Errorf("%w: project legacy call: %v", ErrEncodeFailed, &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
	}
	items := aipapi.NormalizedItems(normalized)
	for i := range items {
		switch items[i].Kind {
		case aipapi.ItemKindToolCall:
			items[i].ID = fmt.Sprintf("tool-call-%d", i)
		case aipapi.ItemKindToolResult:
			items[i].ID = fmt.Sprintf("tool-result-%d", i)
		default:
			items[i].ID = fmt.Sprintf("msg-%d", i)
		}
	}
	return items, nil
}

// EncodeRequest converts a canonical aipapi.Call into WireResponseParam and marshals it to JSON bytes.
func EncodeRequest(call aipapi.Call) ([]byte, error) {
	rawMap, err := encodeRequestParam(call, false, nil)
	if err != nil {
		return nil, err
	}

	// Merge top-level passthrough extensions. Internal carriers
	// (aipapi.IsInternalExtensionKey: the reserved aip. namespace,
	// frontend wire-metadata keys, and the openrouter./
	// nvidia.extra_body. carrier namespaces) are consumed by adapters
	// (ExtInclude above as the wire "include" field); they must not
	// leak as literal wire keys on this protocol.
	for k, v := range call.Extensions {
		if aipapi.IsInternalExtensionKey(k) {
			continue
		}
		if !jsoncodec.Valid(v) {
			return nil, fmt.Errorf("%w: invalid extension %q", ErrEncodeFailed, k)
		}
		rawMap[k] = cloneBytes(v)
	}

	return jsoncodec.Marshal(rawMap)
}

func encodeTools(tools []aipapi.ToolDef) []WireTool {
	var wireTools []WireTool
	for _, t := range tools {
		wireTools = append(wireTools, WireTool{
			Type:        "function",
			Name:        t.Name,
			Description: t.Description,
			Parameters:  cloneBytes(t.Parameters),
		})
	}
	return wireTools
}

func encodeToolChoice(tc aipapi.ToolChoice) (jsoncodec.RawMessage, error) {
	if len(tc.AllowedTools) > 0 {
		refs := make([]WireToolChoiceAllowedToolRef, 0, len(tc.AllowedTools))
		for _, name := range tc.AllowedTools {
			refs = append(refs, WireToolChoiceAllowedToolRef{Type: "function", Name: name})
		}
		mode := "auto"
		switch tc.Mode {
		case aipapi.ToolChoiceNone:
			mode = "none"
		case aipapi.ToolChoiceAny:
			mode = "required"
		}
		tcBytes, err := jsoncodec.Marshal(WireToolChoiceAllowedTools{
			Type:  "allowed_tools",
			Tools: refs,
			Mode:  mode,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: failed to marshal tool_choice: %v", ErrEncodeFailed, err)
		}
		return tcBytes, nil
	} else if tc.Mode != "" {
		switch tc.Mode {
		case aipapi.ToolChoiceAuto:
			return jsoncodec.RawMessage(`"auto"`), nil
		case aipapi.ToolChoiceNone:
			return jsoncodec.RawMessage(`"none"`), nil
		case aipapi.ToolChoiceAny:
			return jsoncodec.RawMessage(`"required"`), nil
		case aipapi.ToolChoiceRequired:
			if tc.Name != "" {
				tcBytes, err := jsoncodec.Marshal(WireToolChoiceFunction{
					Type: "function",
					Name: tc.Name,
				})
				if err != nil {
					return nil, fmt.Errorf("%w: failed to marshal tool_choice: %v", ErrEncodeFailed, err)
				}
				return tcBytes, nil
			}
			return jsoncodec.RawMessage(`"required"`), nil
		}
	}
	return nil, nil
}

func encodeTextFormat(mime string) (jsoncodec.RawMessage, error) {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "" {
		return nil, nil
	}
	var typ string
	switch mime {
	case "text/plain":
		typ = "text"
	case "application/json":
		typ = "json_object"
	default:
		return nil, fmt.Errorf("%w: response MIME type %q is not representable", ErrEncodeFailed, mime)
	}
	textBytes, err := jsoncodec.Marshal(map[string]any{"format": map[string]string{"type": typ}})
	if err != nil {
		return nil, fmt.Errorf("%w: marshal text: %v", ErrEncodeFailed, err)
	}
	return textBytes, nil
}

func encodeReasoningEffort(effort string) (jsoncodec.RawMessage, error) {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return nil, nil
	}
	b, err := jsoncodec.Marshal(struct {
		Effort string `json:"effort"`
	}{Effort: effort})
	if err != nil {
		return nil, fmt.Errorf("%w: marshal reasoning: %v", ErrEncodeFailed, err)
	}
	return b, nil
}

// EncodeItem converts a canonical aipapi.Item into WireItem.
func EncodeItem(item aipapi.Item) (WireItem, error) {
	parts := [2][]aipapi.ContentPart{item.Content, nil}
	if item.ToolResult != nil {
		if item.ToolResult.RawOutput && item.ToolResult.OutputBlob != nil {
			return WireItem{}, fmt.Errorf("%w: raw output: %w", ErrEncodeFailed, aipapi.ErrUnmaterializedContentBlob)
		}
		parts[1] = item.ToolResult.Parts
	}
	for _, group := range parts {
		for _, cp := range group {
			if cp.ChatRefusalContent != "" {
				return WireItem{}, fmt.Errorf("%w: refusal presence/content form cannot be encoded losslessly", ErrEncodeFailed)
			}
		}
	}
	status := string(item.Status)
	if status == "" {
		status = "completed"
	}

	switch item.Kind {
	case aipapi.ItemKindMessage:
		var wireParts []WireContentPart
		for _, cp := range item.Content {
			wPart := encodeContentPart(cp, item.Role)
			wireParts = append(wireParts, wPart)
		}
		partsBytes, err := jsoncodec.Marshal(ensureNonNilSlice(wireParts))
		if err != nil {
			return WireItem{}, fmt.Errorf("marshal message content: %w", err)
		}

		return WireItem{
			ID:      item.ID,
			Type:    "message",
			Status:  status,
			Role:    string(item.Role),
			Phase:   string(item.Phase),
			Content: partsBytes,
		}, nil

	case aipapi.ItemKindItemReference:
		refID := ""
		if item.Reference != nil {
			refID = item.Reference.ID
		}
		return WireItem{
			ID:     refID,
			Type:   "item_reference",
			Status: status,
		}, nil

	case aipapi.ItemKindToolCall:
		callID := ""
		name := ""
		var args jsoncodec.RawMessage
		if item.ToolCall != nil {
			callID = item.ToolCall.CallID
			name = item.ToolCall.Name
			if !utf8.ValidString(item.ToolCall.Arguments) {
				return WireItem{}, fmt.Errorf("openresponses: tool argument text is not valid UTF-8")
			}
			args, _ = jsoncodec.Marshal(item.ToolCall.Arguments)
		}
		return WireItem{
			ID:        item.ID,
			Type:      "function_call",
			Status:    status,
			CallID:    callID,
			Name:      name,
			Arguments: args,
		}, nil

	case aipapi.ItemKindToolResult:
		callID := ""
		name := ""
		outputBytes := jsoncodec.RawMessage(`""`)
		if item.ToolResult != nil {
			callID = item.ToolResult.CallID
			name = item.ToolResult.Name
			if item.ToolResult.RawOutput || item.ToolResult.Output != "" {
				text := item.ToolResult.Output
				if item.ToolResult.RawOutput {
					// Function Call Output is a wire string. Apply the established
					// raw-result text policy only to this adapter-owned value.
					var decoded string
					if jsoncodec.Unmarshal([]byte(text), &decoded) == nil {
						text = decoded
					}
				}
				b, _ := jsoncodec.Marshal(text)
				outputBytes = b
			} else if len(item.ToolResult.Parts) > 0 {
				var wireParts []WireContentPart
				for _, cp := range item.ToolResult.Parts {
					wireParts = append(wireParts, encodeContentPart(cp, aipapi.RoleTool))
				}
				b, _ := jsoncodec.Marshal(wireParts)
				outputBytes = b
			}
		}
		return WireItem{
			ID:     item.ID,
			Type:   "function_call_output",
			Status: status,
			CallID: callID,
			Name:   name,
			Output: outputBytes,
		}, nil

	case aipapi.ItemKindReasoning:
		var reasoningBytes jsoncodec.RawMessage
		var summary, content jsoncodec.RawMessage
		var signature string
		var opaque jsoncodec.RawMessage
		var encrypted jsoncodec.RawMessage
		var encryptedPresent bool
		var summaryPresent, contentPresent bool
		if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			r := item.Reasoning.Reasoning
			if aipapi.ReasoningHasExactResponsesFields(r) {
				if r.SummaryPresent || len(r.Summary) > 0 {
					summary = cloneBytes(r.Summary)
					summaryPresent = true
				}
				if r.ContentPresent || len(r.Content) > 0 {
					content = cloneBytes(r.Content)
					contentPresent = true
				}
				encrypted = cloneBytes(r.EncryptedContent)
				encryptedPresent = r.EncryptedContentPresent || len(r.EncryptedContent) > 0
				signature = r.Signature
				if !dropsDualCarriedResponsesOpaque(r) {
					opaque = cloneBytes(r.Opaque)
				}
				if r.Text != "" || r.Signature != "" || len(opaque) > 0 {
					obj := map[string]any{}
					if r.Text != "" {
						obj["text"] = r.Text
					}
					if r.Signature != "" {
						obj["signature"] = r.Signature
					}
					if len(opaque) > 0 {
						obj["opaque"] = jsoncodec.RawMessage(opaque)
					}
					reasoningBytes, _ = jsoncodec.Marshal(obj)
				}
			} else if r.Text != "" && r.Signature == "" && len(r.Opaque) == 0 {
				b, _ := jsoncodec.Marshal(r.Text)
				reasoningBytes = b
			} else {
				obj := map[string]any{}
				if r.Text != "" {
					obj["text"] = r.Text
				}
				if r.Signature != "" {
					signature = r.Signature
					obj["signature"] = r.Signature
				}
				if len(r.Opaque) > 0 && !dropsDualCarriedResponsesOpaque(r) {
					opaque = cloneBytes(r.Opaque)
					obj["opaque"] = jsoncodec.RawMessage(r.Opaque)
				}
				reasoningBytes, _ = jsoncodec.Marshal(obj)
			}
		}
		return WireItem{
			ID:                               item.ID,
			Type:                             "reasoning",
			Status:                           status,
			Reasoning:                        reasoningBytes,
			Summary:                          summary,
			Content:                          content,
			Signature:                        signature,
			Opaque:                           opaque,
			SummaryPresent:                   summaryPresent,
			ContentPresent:                   contentPresent,
			ReasoningEncryptedContent:        encrypted,
			ReasoningEncryptedContentPresent: encryptedPresent,
		}, nil

	case aipapi.ItemKindCompaction:
		encID := ""
		dialect := ""
		implementor := ""
		encrypted := ""
		var opaque jsoncodec.RawMessage
		if item.Compaction != nil {
			encID = item.Compaction.EncapsulatedID
			dialect = item.Compaction.Dialect
			implementor = item.Compaction.Implementor
			encrypted = item.Compaction.EncryptedContent
			opaque = cloneBytes(item.Compaction.Opaque)
		}
		return WireItem{
			ID:               item.ID,
			Type:             "compaction",
			Status:           status,
			EncapsulatedID:   encID,
			Dialect:          dialect,
			Implementor:      implementor,
			EncryptedContent: encrypted,
			Opaque:           opaque,
		}, nil

	case aipapi.ItemKindExtension:
		wireType := "extension"
		ns := ""
		direction := ""
		var data jsoncodec.RawMessage
		if item.Extension != nil {
			wireType = item.Extension.Type
			ns = item.Extension.Namespace
			direction = item.Extension.Direction
			data = cloneBytes(item.Extension.Data)
		}
		return WireItem{
			ID:        item.ID,
			Type:      wireType,
			Status:    status,
			Namespace: ns,
			Direction: direction,
			Data:      data,
		}, nil
	}

	return WireItem{}, fmt.Errorf("%w: unknown item kind %q", ErrEncodeFailed, item.Kind)
}

// encodeExtensionContentPart emits opaque extension data without parsing or
// re-marshaling it. Identity is carried by the enclosing wire discriminator.
func encodeExtensionContentPart(e *aipapi.ExtensionContentPart) jsoncodec.RawMessage {
	if e == nil {
		return nil
	}
	return cloneBytes(e.Data)
}

// encodeContentPart converts canonical aipapi.ContentPart into WireContentPart.
func encodeContentPart(cp aipapi.ContentPart, role aipapi.Role) WireContentPart {
	switch cp.Kind {
	case aipapi.ContentPartText:
		partType := "input_text"
		if role == aipapi.RoleAssistant {
			partType = "output_text"
		}
		part := WireContentPart{
			Type: partType,
			Text: cp.Text,
		}
		if partType == "output_text" {
			// The pinned profile requires the annotations array on output_text
			// content parts in a response resource.
			part.Annotations = jsoncodec.RawMessage(`[]`)
		}
		return part

	case aipapi.ContentPartImageRef:
		imgBytes, _ := jsoncodec.Marshal(cp.ImageRef)
		return WireContentPart{
			Type:     "input_image",
			ImageURL: imgBytes,
		}

	case aipapi.ContentPartFileRef:
		part := WireContentPart{Type: "input_file", Filename: cp.FileName}
		if cp.FileRef != "" {
			part.FileURL, _ = jsoncodec.Marshal(cp.FileRef)
		}
		if cp.FileData != "" {
			part.FileData, _ = jsoncodec.Marshal(cp.FileData)
		}
		return part

	case aipapi.ContentPartVideoRef:
		videoBytes, _ := jsoncodec.Marshal(cp.VideoRef)
		return WireContentPart{
			Type:     "input_video",
			VideoURL: videoBytes,
		}

	case aipapi.ContentPartExtension:
		if cp.Extension == nil {
			return WireContentPart{Type: "input_text", Text: cp.Text}
		}
		return WireContentPart{
			rawExtension: encodeExtensionContentPart(cp.Extension),
		}

	case aipapi.ContentPartRefusal:
		return WireContentPart{
			Type:    "refusal",
			Refusal: &cp.Refusal,
		}
	}

	partType := "input_text"
	if role == aipapi.RoleAssistant {
		partType = "output_text"
	}
	return WireContentPart{
		Type: partType,
		Text: cp.Text,
	}
}

// OutboundEncodeOptions holds options for encoding an outbound request.
type OutboundEncodeOptions struct {
	Model             string
	Stream            bool
	IncludeExtensions bool
	// MeasureItem, when non-nil, is called with each encoded item's
	// JSON bytes during encoding (after reasoning expansion); a
	// non-nil error aborts the encode. It lets outbound builders
	// enforce per-item byte limits in the same single encode pass
	// instead of pre-encoding every item a second time.
	MeasureItem func(encoded []byte) error
}

// EncodeOutboundRequest encodes a canonical aipapi.Call into an outbound request JSON payload.
func EncodeOutboundRequest(call aipapi.Call, opts OutboundEncodeOptions) ([]byte, error) {
	if call.Options.Verbosity != "" {
		return nil, fmt.Errorf("%w: verbosity is not representable on the pinned OpenResponses profile", ErrEncodeFailed)
	}

	rawMap, err := encodeRequestParam(call, true, opts.MeasureItem)
	if err != nil {
		return nil, err
	}

	if metadata := appmetadata.Filter(call.Session.Metadata); len(metadata) > 0 {
		rawMap["metadata"], _ = jsoncodec.Marshal(metadata)
	}

	// Model key
	modelBytes, err := jsoncodec.Marshal(opts.Model)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal model: %v", ErrEncodeFailed, err)
	}
	rawMap["model"] = modelBytes

	// Stream key
	if opts.Stream {
		rawMap["stream"] = jsoncodec.RawMessage("true")
	} else {
		delete(rawMap, "stream")
	}

	// Merge top-level passthrough extensions. Internal carriers
	// (aipapi.IsInternalExtensionKey) are consumed by adapters
	// (ExtInclude in encodeRequestParam as the wire "include" field);
	// they must not leak as literal wire keys on this protocol.
	if opts.IncludeExtensions {
		for k, v := range call.Extensions {
			if aipapi.IsInternalExtensionKey(k) {
				continue
			}
			if !jsoncodec.Valid(v) {
				return nil, fmt.Errorf("%w: invalid extension %q", ErrEncodeFailed, k)
			}
			if k == "model" || k == "stream" {
				return nil, fmt.Errorf("%w: extension key %q collides with standard parameter", ErrEncodeFailed, k)
			}
			rawMap[k] = cloneBytes(v)
		}
	}

	return jsoncodec.Marshal(rawMap)
}
