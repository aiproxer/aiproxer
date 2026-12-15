package openairesponsesitem

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// BridgeOpenResponsesReasoningPart converts one openresponses-dialect
// reasoning part into an exact Responses reasoning part carrying both
// canonical exact fields and the canonized opaque envelope. The bridge
// is the single eligibility definition shared by admission
// (openaicaps.ResponsesReplaySupportForCall) and execution
// (openairesponses backend): a nil part with a nil error means "leave
// unchanged" only for a foreign dialect; a nil part is an error.
// Identity is never fabricated: parts without an item or part ID fail
// closed, item/part IDs that disagree fail closed instead of silently
// adopting one, and an identity over MaxRefStringBytes fails closed
// (the envelope canonizer bounds total size, not ID length, while
// bridged validation bounds the part ID). A part carrying any opaque
// payload is unbridgeable because the Responses envelope cannot
// represent the OpenResponses opaque field without dropping bytes.
// Text is payload only when no exact field carries it: with neither
// Summary nor Content texts it synthesizes the summary (the text-only
// mapping); as a derived restatement of present Summary/Content texts
// it bridges as a duplicate; distinct Text alongside present exact
// fields fails closed instead of vanishing from the envelope. Status resolves
// to the part's own carrier when set (embedded parts rely on it; a
// containing item's status is a different item's lifecycle) and falls
// back to the status hint only when the part carries none; canonization
// rejects any other status value.
func BridgeOpenResponsesReasoningPart(rp *aipapi.ReasoningPart, idHint, status string) (*aipapi.ReasoningPart, error) {
	if rp == nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenResponsesItemV1 {
		return nil, nil
	}
	if rp.Signature != "" || len(rp.Opaque) > 0 {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	hintID := strings.TrimSpace(idHint)
	partID := strings.TrimSpace(rp.ID)
	if hintID != "" && partID != "" && hintID != partID {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	id := hintID
	if id == "" {
		id = partID
	}
	if id == "" || len(id) > aipapi.MaxRefStringBytes {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	effectiveStatus := strings.TrimSpace(string(rp.Status))
	if effectiveStatus == "" {
		effectiveStatus = strings.TrimSpace(status)
	}
	fields := make(map[string]jsoncodec.RawMessage, 5)
	idBytes, err := jsoncodec.Marshal(id)
	if err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	fields["id"] = idBytes
	fields["type"] = jsoncodec.RawMessage(`"reasoning"`)
	summaryPresent := rp.SummaryPresent || len(rp.Summary) > 0
	synthesizeSummary, err := textSynthesisDecision(rp)
	if err != nil {
		return nil, err
	}
	switch {
	case synthesizeSummary:
		summaryJSON, err := jsoncodec.Marshal([]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{{Type: "summary_text", Text: rp.Text}})
		if err != nil {
			return nil, fmt.Errorf("openairesponses: invalid reasoning item")
		}
		fields["summary"] = summaryJSON
	case summaryPresent:
		fields["summary"] = append(jsoncodec.RawMessage(nil), rp.Summary...)
	default:
		fields["summary"] = jsoncodec.RawMessage(`[]`)
	}
	if rp.ContentPresent || len(rp.Content) > 0 {
		fields["content"] = append(jsoncodec.RawMessage(nil), rp.Content...)
	}
	if rp.EncryptedContentPresent || len(rp.EncryptedContent) > 0 {
		fields["encrypted_content"] = append(jsoncodec.RawMessage(nil), rp.EncryptedContent...)
	}
	if effectiveStatus != "" {
		statusJSON, err := jsoncodec.Marshal(effectiveStatus)
		if err != nil {
			return nil, fmt.Errorf("openairesponses: invalid reasoning item")
		}
		fields["status"] = statusJSON
	}
	raw, err := MarshalEnvelope(fields)
	if err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	canon, carriers, err := CanonizeReasoningItemOpaqueWithCarriers(raw)
	if err != nil {
		return nil, err
	}
	if len(carriers.ID) > aipapi.MaxRefStringBytes {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	// Populate the canonical exact fields alongside the opaque envelope
	// so outbound codecs consume canonical fields and identity while
	// the exact-replay path keeps canonizing the envelope. Carriers come
	// from the canonized form, so they match the envelope byte for byte.
	out := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:    rp.Text,
		Opaque:  canon,
	}
	carriers.ApplyTo(out)
	return out, nil
}

type reasoningFieldItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func reasoningFieldItems(raw jsoncodec.RawMessage) []reasoningFieldItem {
	if len(raw) == 0 {
		return nil
	}
	var items []reasoningFieldItem
	if err := jsoncodec.Unmarshal(raw, &items); err != nil {
		return nil
	}
	return items
}

func reasoningFieldString(raw jsoncodec.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := jsoncodec.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func anyFieldText(items []reasoningFieldItem) bool {
	for _, it := range items {
		if it.Text != "" {
			return true
		}
	}
	return false
}

// textSynthesisDecision reports whether rp.Text must be synthesized into
// the envelope summary. Text synthesizes only when no exact field carries
// any text and the exact carriers are absent or explicitly empty arrays
// (the text-only mapping). Text that restates the present Summary/Content
// texts — producers derive the legacy Text carrier from those fields —
// is a duplicate the envelope already carries. Any other Text alongside
// present exact fields would vanish from the envelope, so it fails
// closed rather than dropping payload under a lossless claim.
func textSynthesisDecision(rp *aipapi.ReasoningPart) (bool, error) {
	if rp.Text == "" {
		return false, nil
	}
	summaryItems := reasoningFieldItems(rp.Summary)
	contentItems := reasoningFieldItems(rp.Content)
	contentString, contentIsString := reasoningFieldString(rp.Content)
	hasSummaryText := anyFieldText(summaryItems)
	hasContentText := anyFieldText(contentItems) || (contentIsString && contentString != "")
	if !hasSummaryText && !hasContentText {
		summaryAbsentOrEmpty := len(rp.Summary) == 0 || string(bytes.TrimSpace(rp.Summary)) == "[]"
		contentAbsentOrEmpty := len(rp.Content) == 0 || string(bytes.TrimSpace(rp.Content)) == "[]"
		if summaryAbsentOrEmpty && contentAbsentOrEmpty {
			return true, nil
		}
		return false, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if derivedTextCandidates(summaryItems, contentItems, contentString, contentIsString)[rp.Text] {
		return false, nil
	}
	return false, fmt.Errorf("openairesponses: invalid reasoning item")
}

func derivedTextCandidates(summaryItems, contentItems []reasoningFieldItem, contentString string, contentIsString bool) map[string]bool {
	candidates := map[string]bool{}
	add := func(s string) {
		if s != "" {
			candidates[s] = true
		}
	}
	var concat strings.Builder
	for _, it := range summaryItems {
		if typ := strings.TrimSpace(it.Type); typ != "" && typ != "summary_text" {
			continue
		}
		if txt := strings.TrimSpace(it.Text); txt != "" {
			concat.WriteString(txt)
		}
	}
	add(concat.String())
	joinNL := func(items []reasoningFieldItem) string {
		texts := []string{}
		for _, it := range items {
			if it.Text != "" {
				texts = append(texts, it.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	add(joinNL(summaryItems))
	add(joinNL(contentItems))
	add(joinNL(append(summaryItems, contentItems...)))
	if contentIsString {
		add(contentString)
	}
	return candidates
}

// BridgeOpenResponsesReasoningCall rewrites every openresponses-dialect
// reasoning part in an item-authoritative call into its exact Responses form,
// walking the same locations the Responses backend projects (standalone
// reasoning items, message content parts, tool-result parts, and instruction
// parts). Calls are item-authoritative (the public legacy
// Messages authority was deleted by the wire-clean-break), so legacy
// messages are not walked here. The call is cloned lazily on the first
// convertible part, so a call without such history is returned unchanged with
// no allocation. Any unbridgeable part fails the whole call: admission and
// execution must agree, so a partially bridged call is never returned.
// The bridged total reasoning payload must also fit
// MaxReasoningBytesPerCall, the bound execution Validate enforces on the
// bridged call; envelope framing can push a valid input over it.
func BridgeOpenResponsesReasoningCall(call aipapi.Call) (aipapi.Call, error) {
	return bridgeOpenResponsesReasoningCall(call, true)
}

// CanBridgeOpenResponsesReasoningCall reports whether
// BridgeOpenResponsesReasoningCall would accept the call, without
// cloning or mutating it. Admission uses it as the read-only eligibility
// definition so the check never deep-clones a call it discards.
func CanBridgeOpenResponsesReasoningCall(call aipapi.Call) bool {
	_, err := bridgeOpenResponsesReasoningCall(call, false)
	return err == nil
}

func bridgeOpenResponsesReasoningCall(call aipapi.Call, mutate bool) (aipapi.Call, error) {
	if !call.HasItemAuthority() {
		return call, nil
	}
	var out aipapi.Call
	cloned := false
	cloneOnce := func() {
		if mutate && !cloned {
			out = aipapi.CloneCall(call)
			cloned = true
		}
	}
	var totalReasoningBytes int64
	bridge := func(rp *aipapi.ReasoningPart, idHint, status string) (*aipapi.ReasoningPart, error) {
		converted, err := BridgeOpenResponsesReasoningPart(rp, idHint, status)
		if err != nil {
			return nil, err
		}
		effective := converted
		if effective == nil {
			effective = rp
		}
		if effective != nil {
			totalReasoningBytes = aipapi.SaturatingAddInt64(totalReasoningBytes, int64(aipapi.ReasoningPayloadBytes(effective)))
			if totalReasoningBytes > aipapi.MaxReasoningBytesPerCall {
				return nil, fmt.Errorf("openairesponses: invalid reasoning item")
			}
		}
		if converted != nil {
			cloneOnce()
		}
		return converted, nil
	}
	for i := range call.Items {
		item := &call.Items[i]
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
			converted, err := bridge(item.Reasoning.Reasoning, item.ID, string(item.Status))
			if err != nil {
				return aipapi.Call{}, err
			}
			if converted != nil && cloned {
				out.Items[i].Reasoning.Reasoning = converted
			}
		}
		for j := range item.Content {
			cp := &item.Content[j]
			if cp.Kind != aipapi.ContentPartReasoning {
				continue
			}
			converted, err := bridge(cp.Reasoning, "", string(item.Status))
			if err != nil {
				return aipapi.Call{}, err
			}
			if converted != nil && cloned {
				out.Items[i].Content[j].Reasoning = converted
			}
		}
		if item.ToolResult != nil {
			for j := range item.ToolResult.Parts {
				cp := &item.ToolResult.Parts[j]
				if cp.Kind != aipapi.ContentPartReasoning {
					continue
				}
				converted, err := bridge(cp.Reasoning, "", string(item.Status))
				if err != nil {
					return aipapi.Call{}, err
				}
				if converted != nil && cloned {
					out.Items[i].ToolResult.Parts[j].Reasoning = converted
				}
			}
		}
	}
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			p := &call.Instructions[i].Parts[j]
			if p.Kind != aipapi.PartReasoning {
				continue
			}
			converted, err := bridge(p.Reasoning, "", "")
			if err != nil {
				return aipapi.Call{}, err
			}
			if converted != nil && cloned {
				out.Instructions[i].Parts[j].Reasoning = converted
			}
		}
	}
	if !cloned {
		return call, nil
	}
	return out, nil
}
