package openresponses

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Plaintext reasoning dialects whose readable text can be bridged into an
// ID-less OpenResponses reasoning item. The OpenResponses input schema
// requires only type+summary on a reasoning item (id is optional), so the
// bridged shape {type:"reasoning",summary:[{type:"summary_text",text:…]}}
// with no id key is spec-legal for custom OpenResponses endpoints. This
// package owns the predicate because both the declaration surface and the
// compat encoder live downstream of the protocol codec, and the codec
// already owns reasoning-part expansion vocabulary.
func isPlaintextReasoningDialect(d aipapi.ReasoningDialect) bool {
	switch aipapi.NormalizeReasoningDialect(d) {
	case aipapi.ReasoningDialectOpenAIChatTextV1, aipapi.ReasoningDialectAnthropicThinkingV1:
		return true
	}
	return false
}

// IsPlaintextBridgeDialect reports whether d names a plaintext dialect
// the bridge can claim per call. The compat backend uses it to narrow
// static declarations: on an opted-in instance a plaintext dialect is
// satisfiable only through the bridge predicate, never statically.
func IsPlaintextBridgeDialect(d string) bool {
	return isPlaintextReasoningDialect(aipapi.ReasoningDialect(d))
}

// BridgePlaintextReasoningPart converts one chat/anthropic plaintext
// reasoning part into an ID-less openresponses.reasoning.v1 part carrying
// the plaintext as a single synthesized summary_text segment. It reports
// false for non-plaintext dialects (exact dialects keep their handling
// unchanged) and for plaintext parts carrying no readable plaintext.
// Extraction mirrors the canonical slice-1 (chatreasoning) semantics:
// Summary segments first, then a bare content string, then content
// segments, then the legacy Text carrier; the first source yielding
// non-whitespace text wins verbatim and whitespace-only sources fall
// through. Kept segments join with a blank line and whitespace-only
// segments are skipped; a malformed carrier parses as empty and falls
// through instead of failing closed. Capsule bytes co-present with
// plaintext (opaque payloads, encrypted content, Anthropic signatures)
// are dropped, never forwarded: the bridged dialect has no slot for
// them. Bridging is therefore lossy for capsule carriers even though
// admission claims the source dialect; callers must surface it
// (BridgePlaintextReasoningCall reports dropped capsule parts and the
// compat backend logs those counts). A part whose only payload is
// capsule bytes carries no plaintext and stays unbridgeable.
func BridgePlaintextReasoningPart(rp *aipapi.ReasoningPart) (*aipapi.ReasoningPart, bool) {
	if rp == nil || !isPlaintextReasoningDialect(rp.Dialect) {
		return nil, false
	}
	plaintext, ok := plaintextReasoningText(rp)
	if !ok {
		return nil, false
	}
	summary, err := jsoncodec.Marshal([]struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "summary_text", Text: plaintext}})
	if err != nil {
		return nil, false
	}
	return &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        summary,
		SummaryPresent: true,
	}, true
}

// plaintextReasoningText extracts the first non-whitespace plaintext
// source in Summary, Content, Text order, mirroring slice-1
// (chatreasoning.plaintextText): Summary/Content carriers hold verbatim
// segment text and outrank Text, which on a dual-carried part is a
// derived trimmed/concatenated restatement. Capsule carriers (Opaque,
// EncryptedContent, Signature) are never read here: co-present capsule
// bytes are dropped by the bridge, and a capsule-only part yields no
// plaintext and fails closed.
func plaintextReasoningText(rp *aipapi.ReasoningPart) (string, bool) {
	if text := segmentTexts(rp.Summary, isSummarySegment); strings.TrimSpace(text) != "" {
		return text, true
	}
	if s, ok := jsonString(rp.Content); ok && strings.TrimSpace(s) != "" {
		return s, true
	}
	if text := segmentTexts(rp.Content, isContentSegment); strings.TrimSpace(text) != "" {
		return text, true
	}
	if strings.TrimSpace(rp.Text) != "" {
		return rp.Text, true
	}
	return "", false
}

type plaintextCarrierItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// isSummarySegment mirrors the Responses frontend decode, which folds
// only summary_text segments (or untyped segments) into Text; foreign-
// typed segments (e.g. refusal) are never counted as plaintext.
func isSummarySegment(item plaintextCarrierItem) bool {
	switch t := strings.TrimSpace(item.Type); t {
	case "", "summary_text":
		return true
	}
	return false
}

// isContentSegment accepts the reasoning-content vocabularies: the
// Responses reasoning_text item type, the plain text item type older
// OpenResponses adapters used, and untyped segments. Foreign-typed
// segments are never counted.
func isContentSegment(item plaintextCarrierItem) bool {
	switch t := strings.TrimSpace(item.Type); t {
	case "", "reasoning_text", "text":
		return true
	}
	return false
}

// segmentTexts mirrors slice-1 chatreasoning.segmentTexts: a malformed
// carrier parses as empty (so extraction falls through to the next
// source), kept segments join with a blank line rather than gluing
// distinct paragraphs together, whitespace-only segments are skipped,
// and kept segment text is preserved verbatim.
func segmentTexts(raw jsoncodec.RawMessage, keep func(plaintextCarrierItem) bool) string {
	if len(raw) == 0 {
		return ""
	}
	var items []plaintextCarrierItem
	if err := jsoncodec.Unmarshal(raw, &items); err != nil {
		return ""
	}
	kept := make([]string, 0, len(items))
	for _, item := range items {
		if keep(item) && strings.TrimSpace(item.Text) != "" {
			kept = append(kept, item.Text)
		}
	}
	return strings.Join(kept, "\n\n")
}

func jsonString(raw jsoncodec.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := jsoncodec.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// hasToolResultReasoning reports whether any tool-result part in the
// call carries reasoning, in any dialect (or a missing payload, which
// the encoder rejects outright). The pinned profile has no wire slot
// for tool-result reasoning: the compat backend's representability
// gate rejects the reasoning part kind in tool results regardless of
// dialect, so such calls are unbridgeable and every plaintext claim
// is withheld instead of claiming into a mid-attempt encoder failure.
func hasToolResultReasoning(call aipapi.Call) bool {
	for i := range call.Items {
		tr := call.Items[i].ToolResult
		if tr == nil {
			continue
		}
		for j := range tr.Parts {
			if tr.Parts[j].Kind != aipapi.ContentPartReasoning {
				continue
			}
			return true
		}
	}
	return false
}

// hasInstructionsReasoning reports whether any instruction part carries
// reasoning. The pinned profile cannot carry instructions reasoning parts
// at all (validateInstructionsRepresentable admits only text and user
// media), for any dialect, so such calls are unbridgeable and every
// plaintext claim is withheld instead of claiming into an encoder failure.
func hasInstructionsReasoning(call aipapi.Call) bool {
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			if call.Instructions[i].Parts[j].Kind == aipapi.PartReasoning {
				return true
			}
		}
	}
	return false
}

// bridgePlaintextReasoningCall is the single eligibility definition
// shared by admission (PlaintextBridgeDialectsForCall, mutate=false)
// and the encoder (BridgePlaintextReasoningCall, mutate=true), so a
// claim is never made for a call the encoder would reject. It walks
// the bridgeable locations — standalone reasoning items and message
// content parts — converting every plaintext part once, counting
// what applying the bridge would rewrite, and checking the bridged
// total against MaxReasoningBytesPerCall. Tool-result reasoning (any
// dialect) and instructions reasoning fail upfront instead of being
// converted: moving the encoder's failures later, after admission
// claimed support, is exactly the mismatch the withholds prevent.
// Eligibility is all-or-nothing: any failure discards the result.
// With mutate=true the call is cloned lazily on the first conversion
// and conversions are applied to the clone by index, so the input is
// never mutated and a call without plaintext history is returned
// unchanged. With mutate=false nothing is cloned or mutated; the
// conversions are computed only for eligibility and discarded.
func bridgePlaintextReasoningCall(call aipapi.Call, mutate bool) (aipapi.Call, PlaintextBridgeReport, error) {
	if hasInstructionsReasoning(call) {
		return aipapi.Call{}, PlaintextBridgeReport{}, fmt.Errorf("openresponses: instructions reasoning cannot be bridged")
	}
	if hasToolResultReasoning(call) {
		return aipapi.Call{}, PlaintextBridgeReport{}, fmt.Errorf("openresponses: tool-result reasoning cannot be bridged")
	}
	var out aipapi.Call
	cloned := false
	cloneOnce := func() {
		if mutate && !cloned {
			out = aipapi.CloneCall(call)
			cloned = true
		}
	}
	var report PlaintextBridgeReport
	var total int64
	bridgePart := func(rp *aipapi.ReasoningPart) (*aipapi.ReasoningPart, error) {
		var converted *aipapi.ReasoningPart
		effective := rp
		if isPlaintextReasoningDialect(dialectOf(rp)) {
			c, ok := BridgePlaintextReasoningPart(rp)
			if !ok {
				return nil, fmt.Errorf("openresponses: unbridgeable plaintext reasoning part")
			}
			converted = c
			report.BridgedParts++
			if rp.Signature != "" || len(rp.Opaque) > 0 || rp.EncryptedContentPresent || len(rp.EncryptedContent) > 0 {
				report.DroppedCapsuleParts++
			}
			effective = converted
			cloneOnce()
		}
		if effective != nil {
			total = aipapi.SaturatingAddInt64(total, int64(aipapi.ReasoningPayloadBytes(effective)))
			if total > aipapi.MaxReasoningBytesPerCall {
				return nil, fmt.Errorf("openresponses: bridged reasoning payload exceeds per-call bound")
			}
		}
		return converted, nil
	}
	for i := range call.Items {
		item := &call.Items[i]
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
			converted, err := bridgePart(item.Reasoning.Reasoning)
			if err != nil {
				return aipapi.Call{}, PlaintextBridgeReport{}, err
			}
			if converted != nil && cloned {
				// The bridged part is ID-less; a standalone item's
				// own ID would otherwise leak a foreign id onto
				// the wire.
				out.Items[i].ID = ""
				out.Items[i].Reasoning.Reasoning = converted
			}
		}
		for j := range item.Content {
			cp := &item.Content[j]
			if cp.Kind != aipapi.ContentPartReasoning {
				continue
			}
			converted, err := bridgePart(cp.Reasoning)
			if err != nil {
				return aipapi.Call{}, PlaintextBridgeReport{}, err
			}
			if converted != nil && cloned {
				out.Items[i].Content[j].Reasoning = converted
			}
		}
	}
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil &&
			isPlaintextReasoningDialect(dialectOf(item.Reasoning.Reasoning)) && item.ID != "" {
			report.ClearedItemIDs++
		}
	}
	if !cloned {
		return call, report, nil
	}
	return out, report, nil
}

// PlaintextBridgeDialectsForCall is the per-call declaration predicate: both
// plaintext dialects are claimed only when the whole call bridges under
// bridgePlaintextReasoningCall; any failure withholds every claim.
func PlaintextBridgeDialectsForCall(call aipapi.Call) []aipapi.ReasoningDialect {
	if _, _, err := bridgePlaintextReasoningCall(call, false); err != nil {
		return nil
	}
	return []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialectAnthropicThinkingV1,
	}
}

func dialectOf(rp *aipapi.ReasoningPart) aipapi.ReasoningDialect {
	if rp == nil {
		return ""
	}
	return rp.Dialect
}

// PlaintextBridgeReport counts what BridgePlaintextReasoningCall rewrote.
// Counts only: callers log them to make the lossy degradation observable
// without ever logging reasoning content.
type PlaintextBridgeReport struct {
	BridgedParts        int
	DroppedCapsuleParts int
	ClearedItemIDs      int
}

// BridgePlaintextReasoningCall rewrites every plaintext-dialect reasoning
// part in the call into its ID-less OpenResponses form; any tool-result
// reasoning fails the call closed. The call is cloned
// lazily on the first conversion, so a call without plaintext history is
// returned unchanged. Any unbridgeable plaintext part fails the whole
// call: admission and execution must agree, so a partially bridged call is
// never returned. The bridged total reasoning payload is rechecked
// against MaxReasoningBytesPerCall because synthesized summary framing
// can push a valid input over the bound. Exact-dialect parts are left
// untouched. The returned report counts bridged parts, parts whose
// capsule carriers (signature, opaque, encrypted content) were dropped,
// and standalone items whose foreign ID was cleared.
func BridgePlaintextReasoningCall(call aipapi.Call) (aipapi.Call, PlaintextBridgeReport, error) {
	return bridgePlaintextReasoningCall(call, true)
}
