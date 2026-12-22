// Package chatreasoning bridges plaintext-bearing historical
// reasoning parts from foreign dialects into the OpenAI Chat
// reasoning-text dialect. It is the single eligibility definition
// shared by admission (openaicaps.ChatReplaySupportForCall) and
// execution (openailegacy.ParamsForCall): the converter rewrites a
// part, the read-only predicate reports whether conversion would
// accept a whole call, and both run the same per-part decision.
//
// Only client- or proxy-observed plaintext crosses. The plaintext
// sources, in priority order, are the part's summary segments, then
// its content segments (reasoning_text items or a bare content
// string), then its Text carrier. Summary and Content outrank Text
// because when a part dual-carries them, Text is a derived
// (trimmed/concatenated) restatement produced by frontend decode
// while Summary/Content hold the verbatim segments. The first
// source yielding non-whitespace text wins; kept segments are
// joined with a blank line, whitespace-only segments skipped.
// Encrypted content, signatures, and opaque payloads never cross:
// a part carrying any capsule payload — a non-null encrypted
// content or a signature — is unbridgeable and fails closed, as
// are capsule-only parts (encrypted-only, signature-only, redacted
// thinking), unknown dialects, parts whose Summary and Content
// carriers hold distinct plaintext (only one could cross), and
// parts whose verbatim carrier is not a segment array (or, for
// Content, a string) so its plaintext cannot be read. Failing
// closed here is what lets admission withhold the dialect and
// degrade explicitly (strip under log_skip, refuse under reject)
// instead of claiming lossless while dropping payload in
// execution. Reasoning located where the Chat encoder has no
// reasoning_content slot (Instructions, tool-result parts,
// non-assistant message items) likewise fails closed in every
// dialect.
package chatreasoning

import (
	"bytes"
	"errors"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// errUnbridgeable is returned for every part the bridge refuses. It
// never carries part bytes, so capsule material cannot leak through
// the error path.
var errUnbridgeable = errors.New("chatreasoning: reasoning part cannot be bridged to chat dialect")

var bridgeableDialects = []aipapi.ReasoningDialect{
	aipapi.ReasoningDialectOpenAIResponsesItemV1,
	aipapi.ReasoningDialectOpenResponsesItemV1,
	aipapi.ReasoningDialectAnthropicThinkingV1,
}

// BridgeableDialects returns the foreign dialects whose plaintext
// this bridge can carry into the chat dialect. The redacted-thinking
// capsule dialect is deliberately absent: it has no plaintext source
// and must never be declared replayable into chat.
func BridgeableDialects() []aipapi.ReasoningDialect {
	return slices.Clone(bridgeableDialects)
}

// IsBridgeableDialect reports whether d (in any spelling admission
// matching would normalize) is a foreign dialect this bridge can
// carry into the chat dialect.
func IsBridgeableDialect(d aipapi.ReasoningDialect) bool {
	return slices.Contains(bridgeableDialects, aipapi.NormalizeReasoningDialect(d))
}

// hasEncryptedCapsule reports whether the part carries an actual
// encrypted payload: present (or carried) and not explicit JSON
// null, which carries no capsule bytes.
func hasEncryptedCapsule(rp *aipapi.ReasoningPart) bool {
	if len(rp.EncryptedContent) == 0 {
		return false
	}
	return !bytes.Equal(bytes.TrimSpace(rp.EncryptedContent), []byte("null"))
}

// hasCapsulePayload reports whether the part carries any capsule
// payload that has no Chat slot: a signature, a non-null encrypted
// content, or an opaque payload. The Responses dialect is the one
// exception for Opaque: its exact-field envelope dual-carries the
// canonical Summary/Content/EncryptedContent fields, so only a
// non-null encrypted_content inside the envelope is an additional
// capsule; an envelope that does not parse as an object is treated
// as an opaque payload. Every other dialect treats any Opaque as a
// capsule — the OpenResponses decoder maps wire opaque and legacy
// reasoning.encrypted_content into ReasoningPart.Opaque, never into
// EncryptedContent.
func hasCapsulePayload(rp *aipapi.ReasoningPart, dialect aipapi.ReasoningDialect) bool {
	if rp.Signature != "" || hasEncryptedCapsule(rp) {
		return true
	}
	if len(rp.Opaque) == 0 || bytes.Equal(bytes.TrimSpace(rp.Opaque), []byte("null")) {
		// Absent and explicit-null opaque carry no payload (record
		// materialization encodes absent carriers as JSON null).
		return false
	}
	if dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return true
	}
	var envelope struct {
		EncryptedContent jsoncodec.RawMessage `json:"encrypted_content"`
	}
	if err := jsoncodec.Unmarshal(rp.Opaque, &envelope); err != nil {
		return true
	}
	return len(envelope.EncryptedContent) > 0 && !bytes.Equal(bytes.TrimSpace(envelope.EncryptedContent), []byte("null"))
}

// BridgeReasoningPartToChat converts one plaintext-bearing foreign
// reasoning part into a chat-dialect part carrying only its
// plaintext. A nil part with a nil error means "leave unchanged" and
// happens only for a native chat-dialect part. Every other refusal —
// a signature or non-null encrypted capsule beside the plaintext,
// distinct Summary+Content plaintext, capsule-only plaintext
// absence, the redacted dialect, an unknown or empty dialect, a
// nil part — is an error, never a silent drop.
func BridgeReasoningPartToChat(rp *aipapi.ReasoningPart) (*aipapi.ReasoningPart, error) {
	if rp == nil {
		return nil, errUnbridgeable
	}
	d := aipapi.NormalizeReasoningDialect(rp.Dialect)
	// A signature, non-null encrypted capsule, or opaque payload
	// has no Chat slot in any dialect, native chat included:
	// crossing only the plaintext would drop it under a lossless
	// claim. Fail closed so admission degrades explicitly.
	if hasCapsulePayload(rp, d) {
		return nil, errUnbridgeable
	}
	switch {
	case d == aipapi.ReasoningDialectOpenAIChatTextV1:
		return nil, nil
	case IsBridgeableDialect(d):
		// Distinct Summary and Content plaintext is the same
		// shape: only the first source could cross.
		summary, content, carriersOK := verbatimCarrierTexts(rp)
		if !carriersOK {
			return nil, errUnbridgeable
		}
		if strings.TrimSpace(summary) != "" && strings.TrimSpace(content) != "" && summary != content {
			return nil, errUnbridgeable
		}
		text, ok := plaintextText(rp.Text, summary, content)
		if !ok {
			return nil, errUnbridgeable
		}
		return &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    text,
		}, nil
	default:
		return nil, errUnbridgeable
	}
}

// verbatimCarrierTexts returns the Summary and Content plaintext
// of a part (content-string form counts as content text), for the
// distinct-carrier check in BridgeReasoningPartToChat. ok is false
// when a present carrier is not the segment-array (or, for Content,
// string) shape: its plaintext cannot be read, so the part is
// unbridgeable rather than falling back to the derived Text carrier
// and silently dropping the unreadable carrier.
func verbatimCarrierTexts(rp *aipapi.ReasoningPart) (summary, content string, ok bool) {
	summary, summaryOK := segmentTexts(rp.Summary, isSummarySegment)
	if !summaryOK {
		return "", "", false
	}
	if s, isString := jsonString(rp.Content); isString {
		return summary, s, true
	}
	content, contentOK := segmentTexts(rp.Content, isContentSegment)
	if !contentOK {
		return "", "", false
	}
	return summary, content, true
}

// PlaintextOf returns the extracted plaintext of a reasoning part using
// the same extraction the bridge applies: Summary, then Content, then
// Text, with whitespace-only sources falling through. It returns "" when
// the part carries no plaintext or a present verbatim carrier cannot be
// read (the bridge fails closed there too, so the derived Text carrier
// cannot vouch for it). Callers comparing plaintext across parts (for
// example lossy-echo eligibility) must use this single definition on
// both sides so the comparison has exactly one meaning.
func PlaintextOf(rp *aipapi.ReasoningPart) string {
	if rp == nil {
		return ""
	}
	summary, content, ok := verbatimCarrierTexts(rp)
	if !ok {
		return ""
	}
	text, _ := plaintextText(rp.Text, summary, content)
	return text
}

// plaintextText extracts the first non-whitespace plaintext source
// in summary, content, Text order. Summary/Content carriers hold
// verbatim segment text and outrank Text, which on a dual-carried
// part is a derived trimmed/concatenated restatement (frontend
// decode derives it from the summary), so Text is only the fallback
// for parts with no verbatim carrier. Whitespace-only sources fall
// through to the next source; wholesale whitespace means the part
// carries no plaintext.
func plaintextText(text, summary, content string) (string, bool) {
	if strings.TrimSpace(summary) != "" {
		return summary, true
	}
	if strings.TrimSpace(content) != "" {
		return content, true
	}
	if strings.TrimSpace(text) != "" {
		return text, true
	}
	return "", false
}

type reasoningFieldItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// isSummarySegment mirrors the Responses frontend decode, which
// folds only summary_text segments (or untyped segments) into Text.
func isSummarySegment(item reasoningFieldItem) bool {
	switch t := strings.TrimSpace(item.Type); t {
	case "", "summary_text":
		return true
	}
	return false
}

// isContentSegment accepts the reasoning-content vocabularies: the
// Responses reasoning_text item type, the OpenResponses output_text
// item type (the official 2026-04-24 spec's reasoning content
// segment), the input_text type the OpenResponses decoder's
// content vocabulary also accepts, the plain text item type older
// OpenResponses adapters used, and untyped segments.
func isContentSegment(item reasoningFieldItem) bool {
	switch t := strings.TrimSpace(item.Type); t {
	case "", "reasoning_text", "output_text", "input_text", "text":
		return true
	}
	return false
}

func segmentTexts(raw jsoncodec.RawMessage, keep func(reasoningFieldItem) bool) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		// Absent and explicit-null carriers hold no segments;
		// null behaves as absent here, unlike encrypted_content
		// presence which the capsule check reads separately.
		return "", true
	}
	var items []reasoningFieldItem
	if err := jsoncodec.Unmarshal(raw, &items); err != nil {
		return "", false
	}
	// Kept segments join with a blank line (the LiteLLM
	// _reasoning_parts_text separator) rather than gluing distinct
	// paragraphs together; whitespace-only segments are skipped and
	// kept segment text is preserved verbatim. A skipped segment
	// type carrying non-empty text makes the carrier unreadable:
	// only one source could cross, so fail closed instead of
	// silently dropping that plaintext.
	kept := make([]string, 0, len(items))
	for _, item := range items {
		if keep(item) {
			if strings.TrimSpace(item.Text) != "" {
				kept = append(kept, item.Text)
			}
			continue
		}
		if strings.TrimSpace(item.Text) != "" {
			return "", false
		}
	}
	return strings.Join(kept, "\n\n"), true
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

// instructionsHaveReasoning reports whether any Instructions
// part is reasoning. Instructions encode as joined plain text or
// plain-text-only instruction messages, so they never carry a
// Chat reasoning_content slot.
func instructionsHaveReasoning(call aipapi.Call) bool {
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			if call.Instructions[i].Parts[j].Kind == aipapi.PartReasoning {
				return true
			}
		}
	}
	return false
}

func itemHasReasoning(item *aipapi.Item) bool {
	if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
		return true
	}
	for j := range item.Content {
		if item.Content[j].Kind == aipapi.ContentPartReasoning {
			return true
		}
	}
	if item.ToolResult != nil {
		for j := range item.ToolResult.Parts {
			if item.ToolResult.Parts[j].Kind == aipapi.ContentPartReasoning {
				return true
			}
		}
	}
	return false
}

func hasChatReasoningSlot(item *aipapi.Item) bool {
	if env := item.MessageEnvelope; env != nil && env.Origin == aipapi.MessageOriginInstructions {
		return false
	}
	role := item.Role
	if env := item.MessageEnvelope; env != nil {
		role = env.Role
	}
	switch item.Kind {
	case aipapi.ItemKindReasoning:
		return item.MessageEnvelope == nil || role == aipapi.RoleAssistant
	case aipapi.ItemKindMessage:
		return role == aipapi.RoleAssistant
	default:
		return false
	}
}

// BridgeReasoningCallToChat rewrites every bridgeable foreign
// reasoning part in the call into its chat form, walking the
// slotted locations the chat backend projects (standalone
// reasoning items and assistant message content parts). Reasoning
// anywhere else (Instructions, tool-result parts, non-assistant
// items) fails closed in any dialect: the Chat encoder has no
// wire slot for it. Legacy-authority calls (no item trajectory)
// pass through unchanged under the same rule. Conversion is
// copy-on-write: the Items slice, converted items, and their
// Content slices are cloned lazily on the first converted part
// (measurement: ~5x fewer allocations than a deep CloneCall on a
// tool-bearing call), untouched substructures are shared with the
// input, and the caller's call is never mutated. A call without
// convertible history is returned unchanged with no allocation.
// Any unbridgeable part fails the whole call: admission and
// execution must agree, so a partially bridged call is never
// returned. The bridged total reasoning payload must also fit
// MaxReasoningBytesPerCall, the bound execution validation enforces
// on the bridged call; no new size limit is introduced.
func BridgeReasoningCallToChat(call aipapi.Call) (aipapi.Call, error) {
	out, _, _, err := bridgeReasoningCallToChat(call, true)
	return out, err
}

// ClassifyReasoningForChat reports, in one read-only walk, whether
// the call carries reasoning where the Chat encoder has no
// reasoning_content slot (outsideSlot: Instructions, tool-result
// parts, non-assistant message items — unbridgeable in every
// dialect, native chat included) and whether
// BridgeReasoningCallToChat would otherwise accept the call
// (bridgeable). outsideSlot is checked across the whole call and
// takes precedence, so bridgeable is false whenever outsideSlot
// is true; admission narrowing relies on that precedence to
// withhold every dialect claim, native chat included.
// nativeCapsule separately reports a native chat-dialect part
// carrying a capsule payload (signature, non-null encrypted
// content, or opaque): the encoder emits only its Text, so
// admission must withhold the native claim for such a call even
// though the chat dialect otherwise passes through natively.
// The only
// slotted locations are bare reasoning items and assistant
// message items (the envelope role wins when enveloped), outside
// instruction-origin groups. Classification never clones or
// mutates the call.
func ClassifyReasoningForChat(call aipapi.Call) (outsideSlot, bridgeable, nativeCapsule bool) {
	_, outsideSlot, nativeCapsule, err := bridgeReasoningCallToChat(call, false)
	return outsideSlot, err == nil, nativeCapsule
}

func bridgeReasoningCallToChat(call aipapi.Call, mutate bool) (aipapi.Call, bool, bool, error) {
	outsideSlot := instructionsHaveReasoning(call)
	var out aipapi.Call
	cloned := false
	var contentCloned []bool
	// Copy-on-write: only the Items slice header, the items that
	// carry a converted part, and those items' Content slices are
	// copied. Untouched substructures (Tools, Extensions,
	// Instructions, unconverted items) are shared with the input,
	// which is never mutated. The sole production caller
	// (ParamsForCall) only reads the bridged call.
	cloneOnce := func() {
		if mutate && !cloned {
			out = call
			out.Items = slices.Clone(call.Items)
			cloned = true
		}
	}
	cloneContentOnce := func(i int) {
		if contentCloned == nil {
			contentCloned = make([]bool, len(call.Items))
		}
		if !contentCloned[i] {
			out.Items[i].Content = slices.Clone(call.Items[i].Content)
			contentCloned[i] = true
		}
	}
	nativeCapsule := false
	var totalReasoningBytes int64
	bridge := func(rp *aipapi.ReasoningPart) (*aipapi.ReasoningPart, error) {
		if rp != nil {
			if d := aipapi.NormalizeReasoningDialect(rp.Dialect); d == aipapi.ReasoningDialectOpenAIChatTextV1 && hasCapsulePayload(rp, d) {
				nativeCapsule = true
			}
		}
		converted, err := BridgeReasoningPartToChat(rp)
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
				return nil, errUnbridgeable
			}
		}
		if converted != nil {
			cloneOnce()
		}
		return converted, nil
	}
	// One walk serves conversion, the payload cap, and slot
	// classification. An outside-slot item is never converted:
	// converting it would only move a silent drop or the encoder's
	// failure later, after admission claimed lossless. Slot
	// detection continues past the first bridge failure so
	// outsideSlot keeps precedence over every other refusal.
	var firstErr error
	for i := range call.Items {
		item := &call.Items[i]
		if itemHasReasoning(item) && !hasChatReasoningSlot(item) {
			outsideSlot = true
			continue
		}
		if firstErr != nil {
			continue
		}
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
			converted, err := bridge(item.Reasoning.Reasoning)
			if err != nil {
				firstErr = err
				continue
			}
			if converted != nil && cloned {
				reasoningItem := *call.Items[i].Reasoning
				reasoningItem.Reasoning = converted
				out.Items[i].Reasoning = &reasoningItem
			}
		}
		for j := range item.Content {
			cp := &item.Content[j]
			if cp.Kind != aipapi.ContentPartReasoning {
				continue
			}
			converted, err := bridge(cp.Reasoning)
			if err != nil {
				firstErr = err
				break
			}
			if converted != nil && cloned {
				cloneContentOnce(i)
				out.Items[i].Content[j].Reasoning = converted
			}
		}
	}
	if outsideSlot {
		return aipapi.Call{}, true, nativeCapsule, errUnbridgeable
	}
	if firstErr != nil {
		return aipapi.Call{}, false, nativeCapsule, firstErr
	}
	if !cloned {
		return call, false, nativeCapsule, nil
	}
	return out, false, nativeCapsule, nil
}
