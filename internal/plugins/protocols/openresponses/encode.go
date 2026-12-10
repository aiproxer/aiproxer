package openresponses

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func encodeRequestParam(call aipapi.Call, includeReasoning bool) (map[string]jsoncodec.RawMessage, error) {
	var instructions *string
	items := call.Items
	if len(call.Instructions) == 1 && call.Instructions[0].Role == aipapi.RoleSystem &&
		call.Instructions[0].Name == nil && len(call.Instructions[0].Parts) == 1 &&
		call.Instructions[0].Parts[0].Kind == aipapi.PartText {
		text := call.Instructions[0].Parts[0].Text
		instructions = &text
	} else if len(call.Instructions) > 0 {
		for i, msg := range call.Instructions {
			if msg.Name != nil {
				return nil, fmt.Errorf("%w: Instructions[%d].Name is not representable", ErrEncodeFailed, i)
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
				return nil, fmt.Errorf("%w: Instructions[%d].Parts[%d] kind %q is not representable for role %q", ErrEncodeFailed, i, j, part.Kind, msg.Role)
			}
		}
		items = aipapi.NormalizedItems(call)
	}

	var wireItems []WireItem
	for i, item := range items {
		wItem, err := EncodeItem(item)
		if err != nil {
			return nil, fmt.Errorf("encode item[%d]: %w", i, err)
		}
		wireItems = append(wireItems, wItem)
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

// EncodeRequest converts a canonical aipapi.Call into WireResponseParam and marshals it to JSON bytes.
func EncodeRequest(call aipapi.Call) ([]byte, error) {
	rawMap, err := encodeRequestParam(call, false)
	if err != nil {
		return nil, err
	}

	// Merge top-level extensions
	for k, v := range call.Extensions {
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
		if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			r := item.Reasoning.Reasoning
			if aipapi.ReasoningHasExactResponsesFields(r) {
				if r.SummaryPresent || len(r.Summary) > 0 {
					summary = cloneBytes(r.Summary)
				}
				if r.ContentPresent || len(r.Content) > 0 {
					content = cloneBytes(r.Content)
				}
				encrypted = cloneBytes(r.EncryptedContent)
				encryptedPresent = r.EncryptedContentPresent
				signature = r.Signature
				opaque = cloneBytes(r.Opaque)
				if r.Text != "" || r.Signature != "" || len(r.Opaque) > 0 {
					obj := map[string]any{}
					if r.Text != "" {
						obj["text"] = r.Text
					}
					if r.Signature != "" {
						obj["signature"] = r.Signature
					}
					if len(r.Opaque) > 0 {
						obj["opaque"] = jsoncodec.RawMessage(r.Opaque)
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
				if len(r.Opaque) > 0 {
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
}

// EncodeOutboundRequest encodes a canonical aipapi.Call into an outbound request JSON payload.
func EncodeOutboundRequest(call aipapi.Call, opts OutboundEncodeOptions) ([]byte, error) {
	if call.Options.Verbosity != "" {
		return nil, fmt.Errorf("%w: verbosity is not representable on the pinned OpenResponses profile", ErrEncodeFailed)
	}

	rawMap, err := encodeRequestParam(call, true)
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

	// Merge top-level extensions
	if opts.IncludeExtensions {
		for k, v := range call.Extensions {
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
