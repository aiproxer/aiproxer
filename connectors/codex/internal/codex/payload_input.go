package codex

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/connectors/codex/internal/jsonpresence"
	"github.com/aiproxer/aiproxer/connectors/codex/internal/responseitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type inputItem interface {
	inputItem()
}

type textMessageItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content string `json:"content"`
	phase   string
}

func (textMessageItem) inputItem() {}

type richMessageItem struct {
	Type    string         `json:"type"`
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
	phase   string
}

func (richMessageItem) inputItem() {}

type functionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

func (functionCallOutputItem) inputItem() {}

type functionCallItem struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func (functionCallItem) inputItem() {}

type opaqueResponseItem struct {
	raw jsoncodec.RawMessage
}

func (opaqueResponseItem) inputItem() {}

func (i opaqueResponseItem) MarshalJSON() ([]byte, error) {
	if !jsoncodec.Valid(i.raw) {
		return nil, fmt.Errorf("%s: invalid opaque response item", ID)
	}
	return append([]byte(nil), i.raw...), nil
}

type contentBlock interface {
	contentBlock()
}

type inputTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (inputTextPart) contentBlock() {}

type inputImagePart struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

func (inputImagePart) contentBlock() {}

type inputFilePart struct {
	Type     string `json:"type"`
	FileData string `json:"file_data"`
	Filename string `json:"filename"`
}

func (inputFilePart) contentBlock() {}

// resolveCodexInstructions builds the Codex `instructions` field. The Codex Responses API
// rejects system-role items in `input`, so system messages from the conversation are folded
// into instructions (deduplicated against explicit instructions, e.g. the codex-client-compat
// bridge). Falls back to the default Codex instruction only when no system content is present.
func resolveCodexInstructions(call *aipapi.Call) string {
	instructions := joinInstructionText(call.Instructions)
	for _, sysText := range systemMessageTexts(call) {
		if sysText == "" || instructionHasBlock(instructions, sysText) {
			continue
		}
		if instructions != "" {
			instructions += "\n\n" + sysText
		} else {
			instructions = sysText
		}
	}
	if strings.TrimSpace(instructions) == "" {
		return defaultCodexInstruction
	}
	return instructions
}

// instructionHasBlock reports whether instructions already contains block as a complete
// \n\n-delimited block. Substring containment is intentionally NOT used: a short system
// message that happens to be a substring of a longer instruction block (e.g. "Be concise."
// within "Be concise and helpful.") must still be merged rather than silently dropped. Only
// an exact full-block match (e.g. the codex-client-compat bridge re-sent verbatim) is a dup.
func instructionHasBlock(instructions, block string) bool {
	if block == "" {
		return false
	}
	for part := range strings.SplitSeq(instructions, "\n\n") {
		if part == block {
			return true
		}
	}
	return false
}

// systemMessageTexts returns the folded system blocks of the call for either
// authority: legacy system messages, or ordered system message items (which
// is also where a converted legacy system message lands).
func systemMessageTexts(call *aipapi.Call) []string {
	if call.HasItemAuthority() {
		var out []string
		for _, item := range call.Items {
			if item.Kind != aipapi.ItemKindMessage || item.Role != aipapi.RoleSystem {
				continue
			}
			var b strings.Builder
			for _, p := range item.Content {
				if p.Kind != aipapi.ContentPartText || strings.TrimSpace(p.Text) == "" {
					continue
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(p.Text)
			}
			if b.Len() > 0 {
				out = append(out, b.String())
			}
		}
		return out
	}
	normalized := *call
	if normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil || !adapted.HasItemAuthority() {
			return nil
		}
		normalized = adapted
	} else if !normalized.HasItemAuthority() {
		return nil
	}
	return systemMessageTexts(&normalized)
}

func joinInstructionText(insts []aipapi.Message) string {
	var b strings.Builder
	for _, m := range insts {
		for _, p := range m.Parts {
			if p.Kind != aipapi.PartText {
				continue
			}
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(p.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func normalizeCompactionInputItems(items []inputItem) ([]inputItem, error) {
	out := cloneInputItems(items)
	for i, item := range out {
		opaque, ok := item.(opaqueResponseItem)
		if !ok {
			continue
		}
		var header struct {
			Type string `json:"type"`
		}
		if jsoncodec.Unmarshal(opaque.raw, &header) != nil {
			return nil, fmt.Errorf("%s: invalid exact replay item", ID)
		}
		var canon jsoncodec.RawMessage
		var err error
		switch header.Type {
		case "reasoning":
			canon, err = responseitem.CanonizeReasoningItemForInput(opaque.raw)
		case "compaction_summary":
			canon, err = responseitem.CanonizeCompactionSummaryItemOpaque(opaque.raw)
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: invalid exact replay item", ID)
		}
		out[i] = opaqueResponseItem{raw: canon}
	}
	return out, nil
}

// orderedConversationItems returns the item-authority conversation for call.
// Item-authority calls pass through unchanged. Legacy calls are converted
// once through checked entry normalization; Call.Instructions remains a
// separate envelope folded by resolveCodexInstructions, never conversation
// input. The conversion is a per-call local view; nothing is retained on
// engine state.
func orderedConversationItems(call *aipapi.Call) ([]aipapi.Item, error) {
	if call.HasItemAuthority() {
		return call.Items, nil
	}
	normalized := *call
	if normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return nil, fmt.Errorf("%s: project legacy call: %w", ID, err)
		}
		normalized = adapted
	}
	if !normalized.HasItemAuthority() {
		return nil, fmt.Errorf("%s: project legacy call: %w", ID, &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
	}
	return normalized.Items, nil
}

func buildInputItems(call *aipapi.Call) ([]inputItem, error) {
	if call.HasItemAuthority() {
		if err := call.Validate(); err != nil {
			return nil, fmt.Errorf("%s: invalid exact input: %w", ID, err)
		}
	}
	items, err := orderedConversationItems(call)
	if err != nil {
		return nil, err
	}
	return buildItemAuthorityInputItems(items, len(call.Tools) > 0)
}

// buildItemAuthorityInputItems is the single ordered wire build. hasTools
// selects the no-tools text adaptation for tool calls/results (ordinary
// payload only; the native-history exact builder always passes true so its
// fingerprints stay independent of the tools projection).
func buildItemAuthorityInputItems(items []aipapi.Item, hasTools bool) ([]inputItem, error) {
	out := make([]inputItem, 0, len(items))
	for i, item := range items {
		field := fmt.Sprintf("Items[%d]", i)
		switch item.Kind {
		case aipapi.ItemKindMessage:
			switch item.Role {
			case aipapi.RoleSystem:
				// Folded into the instructions field (resolveCodexInstructions);
				// system items are not legal Responses input items.
				continue
			case aipapi.RoleUser, aipapi.RoleDeveloper, aipapi.RoleAssistant:
			default:
				return nil, fmt.Errorf("%s: message role %q is not legal in Codex input items", field, item.Role)
			}
			content, err := messageContentToInputItems(item)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			out = append(out, content...)
		case aipapi.ItemKindReasoning:
			if item.Reasoning == nil || item.Reasoning.Reasoning == nil {
				return nil, fmt.Errorf("%s: reasoning payload is required", field)
			}
			if item.Reasoning.Reasoning.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
				return nil, fmt.Errorf("%s: unsupported reasoning input dialect %q", field, item.Reasoning.Reasoning.Dialect)
			}
			canon, err := responseitem.CanonizeReasoningItemOpaque(item.Reasoning.Reasoning.Opaque)
			if err != nil {
				return nil, fmt.Errorf("%s: invalid reasoning input item: %w", field, err)
			}
			out = append(out, opaqueResponseItem{raw: canon})
		case aipapi.ItemKindToolCall:
			if item.ToolCall == nil {
				return nil, fmt.Errorf("%s: tool call payload is required", field)
			}
			callItem := functionCallItem{
				Type: "function_call", ID: item.ID, CallID: item.ToolCall.CallID,
				Name: item.ToolCall.Name, Arguments: string(item.ToolCall.Arguments),
			}
			if !hasTools {
				out = append(out, textMessageItem{
					Type: "message", Role: "assistant",
					Content: noToolsFunctionCallText(callItem),
				})
				continue
			}
			out = append(out, callItem)
		case aipapi.ItemKindToolResult:
			if item.ToolResult == nil {
				return nil, fmt.Errorf("%s: tool result payload is required", field)
			}
			if !hasTools {
				out = append(out, textMessageItem{
					Type: "message", Role: "user",
					Content: noToolsToolResultItemText(item),
				})
				continue
			}
			out = append(out, functionCallOutputItem{Type: "function_call_output", CallID: item.ToolResult.CallID, Output: item.ToolResult.Output})
		case aipapi.ItemKindCompaction:
			if item.Compaction == nil {
				return nil, fmt.Errorf("%s: invalid compaction item", field)
			}
			raw := item.Compaction.Opaque
			if len(raw) == 0 {
				if strings.TrimSpace(item.Compaction.EncapsulatedID) == "" && strings.TrimSpace(item.Compaction.EncryptedContent) == "" {
					return nil, fmt.Errorf("%s: invalid compaction item", field)
				}
				raw, _ = jsoncodec.Marshal(map[string]any{
					"type": "compaction", "id": item.Compaction.EncapsulatedID,
					"encrypted_content": item.Compaction.EncryptedContent,
				})
			}
			var header struct {
				Type string `json:"type"`
			}
			if !jsoncodec.Valid(raw) || jsoncodec.Unmarshal(raw, &header) != nil || header.Type != "compaction" {
				return nil, fmt.Errorf("%s: invalid compaction item", field)
			}
			out = append(out, opaqueResponseItem{raw: append(jsoncodec.RawMessage(nil), raw...)})
		default:
			return nil, fmt.Errorf("%s: unsupported exact input item kind %q", field, item.Kind)
		}
	}
	return out, nil
}

// messageContentToInputItems projects one message item's content, splitting
// reasoning content parts out as opaque reasoning items in source order
// (the form a legacy assistant reasoning part takes after the checked
// projection). A single text part stays a plain text message item; a rich
// message drops whitespace-only text parts, matching the established legacy
// rich-message build.
func messageContentToInputItems(item aipapi.Item) ([]inputItem, error) {
	if len(item.Content) == 1 && item.Content[0].Kind == aipapi.ContentPartText {
		return []inputItem{textMessageItem{
			Type: "message", Role: roleString(item.Role), Content: item.Content[0].Text, phase: string(item.Phase),
		}}, nil
	}
	var out []inputItem
	var pending []contentBlock
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if len(pending) == 1 {
			if text, ok := pending[0].(inputTextPart); ok {
				out = append(out, textMessageItem{Type: "message", Role: roleString(item.Role), Content: text.Text, phase: string(item.Phase)})
				pending = pending[:0]
				return
			}
		}
		out = append(out, richMessageItem{Type: "message", Role: roleString(item.Role), Content: append([]contentBlock(nil), pending...), phase: string(item.Phase)})
		pending = pending[:0]
	}
	for _, p := range item.Content {
		switch p.Kind {
		case aipapi.ContentPartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			pending = append(pending, inputTextPart{Type: "input_text", Text: p.Text})
		case aipapi.ContentPartImageRef:
			pending = append(pending, inputImagePart{Type: "input_image", ImageURL: p.ImageRef})
		case aipapi.ContentPartFileRef:
			data, err := fileDataFromContentPart(p)
			if err != nil {
				return nil, err
			}
			pending = append(pending, inputFilePart{Type: "input_file", FileData: data, Filename: p.FileName})
		case aipapi.ContentPartReasoning:
			if p.Reasoning == nil {
				return nil, newNativeHistoryBuildError("malformed_item")
			}
			if p.Reasoning.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
				return nil, newNativeHistoryBuildError("unsupported_dialect")
			}
			if len(p.Reasoning.Opaque) > aipapi.MaxReasoningOpaqueBytes {
				return nil, newNativeHistoryBuildError("oversized_opaque")
			}
			canon, err := responseitem.CanonizeReasoningItemOpaque(p.Reasoning.Opaque)
			if err != nil {
				return nil, newNativeHistoryBuildError("invalid_opaque")
			}
			flush()
			out = append(out, opaqueResponseItem{raw: canon})
		default:
			return nil, fmt.Errorf("unsupported exact message content kind %q", p.Kind)
		}
	}
	flush()
	if len(item.Content) == 0 {
		out = append(out, richMessageItem{Type: "message", Role: roleString(item.Role), Content: []contentBlock{}, phase: string(item.Phase)})
	}
	return out, nil
}

// fileDataFromContentPart resolves the inline file_data for one file content
// part: the inline FileData when carried, else the base64 payload of a data
// URL reference (the legacy file-part form after projection).
func fileDataFromContentPart(p aipapi.ContentPart) (string, error) {
	if p.FileData != "" {
		return p.FileData, nil
	}
	if _, b64, ok := stripDataURLBase64(p.FileRef); ok {
		return b64, nil
	}
	if p.FileRef != "" {
		return "", fmt.Errorf("file part requires a data URL")
	}
	return "", nil
}

func noToolsFunctionCallText(item inputItem) string {
	fc, ok := item.(functionCallItem)
	if !ok {
		return "Prior assistant tool call (tools unavailable in this request)."
	}
	var b strings.Builder
	b.WriteString("Prior assistant tool call (tools unavailable in this request).")
	if strings.TrimSpace(fc.CallID) != "" {
		b.WriteString(" call_id=")
		b.WriteString(strings.TrimSpace(fc.CallID))
		b.WriteByte('.')
	}
	if strings.TrimSpace(fc.Name) != "" {
		b.WriteString(" name=")
		b.WriteString(strings.TrimSpace(fc.Name))
		b.WriteByte('.')
	}
	if strings.TrimSpace(fc.Arguments) != "" {
		b.WriteString(" arguments=")
		b.WriteString(strings.TrimSpace(fc.Arguments))
	}
	return b.String()
}

// noToolsToolResultItemText renders an ordered tool result as the plain
// conversation text used when the request carries no callable tools.
func noToolsToolResultItemText(item aipapi.Item) string {
	var b strings.Builder
	b.WriteString("Prior tool output (tools unavailable in this request).")
	if id := strings.TrimSpace(item.ToolResult.CallID); id != "" {
		b.WriteString(" call_id=")
		b.WriteString(id)
		b.WriteByte('.')
	}
	output := item.ToolResult.Output
	if item.ToolResult.RawOutput {
		output = toolResultDisplayText([]byte(output))
	}
	if output != "" {
		b.WriteByte('\n')
		b.WriteString(output)
	}
	return b.String()
}

func toolResultDisplayText(raw jsoncodec.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if jsoncodec.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return string(raw)
}

func partToFunctionCallItem(p aipapi.Part) (inputItem, bool, error) {
	if p.Kind != aipapi.PartJSON || len(p.Content) == 0 {
		return nil, false, nil
	}
	// Canonical parts carry the tool identity at the top level and Content is
	// the argument text. Use those bytes verbatim; a JSON string document keeps
	// its quotes.
	callID := strings.TrimSpace(p.ToolCallID)
	name := strings.TrimSpace(p.ToolName)
	if callID != "" || name != "" {
		if callID == "" || name == "" {
			return nil, false, newNativeHistoryBuildError("missing_call_id")
		}
		return functionCallItem{
			Type:      "function_call",
			CallID:    callID,
			Name:      name,
			Arguments: string(p.Content),
		}, true, nil
	}
	// Legacy envelope continuation: an older frontend kept the Responses
	// function_call object inside Content and left the top-level identity empty.
	var v struct {
		Type      string               `json:"type"`
		ID        string               `json:"id"`
		CallID    string               `json:"call_id"`
		Name      string               `json:"name"`
		Arguments jsoncodec.RawMessage `json:"arguments"`
		Function  struct {
			Name      string               `json:"name"`
			Arguments jsoncodec.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if err := jsoncodec.Unmarshal(p.Content, &v); err != nil {
		return nil, false, nil
	}
	t := strings.TrimSpace(v.Type)
	// Accept Responses-style ("function_call" or empty) and Chat Completions-style
	// ("function") assistant tool calls. Any other concrete type is not a function call.
	if t != "" && t != "function_call" && t != "function" {
		return nil, false, nil
	}
	// Chat Completions carries the call id as "id" and the name/arguments under
	// "function"; Responses carries them at the top level as "call_id"/"name".
	callID = strings.TrimSpace(v.CallID)
	if callID == "" {
		callID = strings.TrimSpace(v.ID)
	}
	name = strings.TrimSpace(v.Name)
	args := v.Arguments
	if name == "" {
		name = strings.TrimSpace(v.Function.Name)
		args = v.Function.Arguments
	}
	if callID == "" || name == "" {
		return nil, false, newNativeHistoryBuildError("missing_call_id")
	}
	argStr := "{}"
	if jsonpresence.IsPresentNonNullJSON(args) {
		switch args[0] {
		case '"':
			var s string
			if err := jsoncodec.Unmarshal(args, &s); err != nil {
				return nil, false, fmt.Errorf("%s: function_call arguments: %w", ID, err)
			}
			argStr = s
		default:
			argStr = string(args)
		}
	}
	item := functionCallItem{
		Type:      "function_call",
		CallID:    callID,
		Name:      name,
		Arguments: argStr,
	}
	// Preserve the Responses-style item id only when it is distinct from the call_id
	// (i.e. a separate call_id was supplied). For Chat Completions the id IS the call
	// id, so do not duplicate it as the item id.
	if strings.TrimSpace(v.ID) != "" && strings.TrimSpace(v.CallID) != "" {
		item.ID = strings.TrimSpace(v.ID)
	}
	return item, true, nil
}

func roleString(r aipapi.Role) string {
	switch r {
	case aipapi.RoleUser:
		return "user"
	case aipapi.RoleDeveloper:
		return "developer"
	case aipapi.RoleAssistant:
		return "assistant"
	case aipapi.RoleSystem:
		return "system"
	default:
		return "user"
	}
}

func stripDataURLBase64(dataURL string) (mime, b64 string, ok bool) {
	rest, ok := strings.CutPrefix(dataURL, "data:")
	if !ok {
		return "", "", false
	}
	mime, enc, found := strings.Cut(rest, ";")
	if !found {
		return "", "", false
	}
	const prefix = "base64,"
	encBody, ok := strings.CutPrefix(enc, prefix)
	if !ok {
		return "", "", false
	}
	return mime, encBody, true
}
