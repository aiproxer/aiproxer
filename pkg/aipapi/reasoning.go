package aipapi

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ReasoningDialect identifies a provider-neutral replay payload shape for historical reasoning.
// Dialects are adapter-owned vocabulary; canonical contracts store the ID only.
type ReasoningDialect string

// Initial reasoning replay dialect IDs. Adapters own wire meaning; these IDs are stable catalog keys.
const (
	ReasoningDialectOpenAIChatTextV1            ReasoningDialect = "openai.chat.reasoning_text.v1"
	ReasoningDialectOpenAIResponsesItemV1       ReasoningDialect = "openai.responses.reasoning_item.v1"
	ReasoningDialectOpenResponsesItemV1         ReasoningDialect = "openresponses.reasoning.v1"
	ReasoningDialectAnthropicThinkingV1         ReasoningDialect = "anthropic.thinking.v1"
	ReasoningDialectAnthropicRedactedThinkingV1 ReasoningDialect = "anthropic.redacted_thinking.v1"
	// ReasoningDialectGeminiThoughtV1 carries one Gemini thought part:
	// Text is the thought text (empty for a signature-only part) and the
	// opaque thoughtSignature rides in Opaque as a JSON string holding the
	// wire base64 value. The Opaque carrier is used because it round-trips
	// through the 8MiB opaque cap and every backendplugin ABI conversion,
	// unlike Signature (8KiB cap, dropped by the legacy/event ABI paths).
	ReasoningDialectGeminiThoughtV1 ReasoningDialect = "gemini.thought.v1"
)

// NormalizeReasoningDialect returns the canonical dialect form: trim space and lowercase.
// Unknown dialect IDs remain valid when non-empty after normalization and within bounds.
func NormalizeReasoningDialect(d ReasoningDialect) ReasoningDialect {
	return ReasoningDialect(strings.ToLower(strings.TrimSpace(string(d))))
}

// NormalizeReasoningDialects normalizes, omits empty, deduplicates, and sorts dialect IDs.
func NormalizeReasoningDialects(in []ReasoningDialect) []ReasoningDialect {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[ReasoningDialect]struct{}, len(in))
	out := make([]ReasoningDialect, 0, len(in))
	for _, d := range in {
		if n := NormalizeReasoningDialect(d); n != "" {
			if _, ok := seen[n]; !ok {
				seen[n] = struct{}{}
				out = append(out, n)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// ReasoningPart is the provider-neutral historical reasoning payload for PartReasoning.
// At least one of the legacy carriers or official exact fields must be present.
type ReasoningPart struct {
	Dialect ReasoningDialect
	// ID carries the provider reasoning-item identity this part was
	// decoded from. Standalone reasoning items also carry it as
	// Item.ID; embedded parts have no surrounding item and rely on
	// this field. Empty means no identity is known; adapters must
	// never fabricate one (#2886).
	ID string
	// Status carries the provider reasoning-item lifecycle status this part
	// was decoded from. Standalone reasoning items also carry it as
	// Item.Status; embedded parts have no surrounding item and rely on this
	// field. Empty means unknown; consumers apply the item status or the
	// completed default rather than fabricating a different status.
	Status    ItemStatus
	Text      string
	Signature string
	Opaque    jsoncodec.RawMessage

	// Summary and Content preserve the official OpenResponses reasoning-item
	// arrays when the canonical adapter can carry them without flattening.
	// They remain raw JSON because their element vocabulary is protocol-owned.
	Summary        jsoncodec.RawMessage
	SummaryPresent bool
	Content        jsoncodec.RawMessage
	ContentPresent bool
	// EncryptedContent preserves the official encrypted_content value,
	// including JSON null. EncryptedContentPresent distinguishes an omitted
	// field from an explicitly present null value.
	EncryptedContent        jsoncodec.RawMessage
	EncryptedContentPresent bool
}

// ReasoningHasExactResponsesFields reports whether rp carries any official
// OpenResponses reasoning-item fields rather than only the legacy text carrier.
func ReasoningHasExactResponsesFields(rp *ReasoningPart) bool {
	return rp != nil && (rp.SummaryPresent || rp.ContentPresent || rp.EncryptedContentPresent || len(rp.Summary) > 0 || len(rp.Content) > 0 || len(rp.EncryptedContent) > 0)
}

// ReasoningPayloadBytes returns ID+Status+Text+Signature byte length plus the
// reasoning carrier bytes (dialect excluded). On an exact Responses part the
// opaque envelope encloses the canonical Summary/Content/EncryptedContent
// fields (dual-carried at decode/assembly time), so the carrier charges the
// larger of the two and never double-counts; a stub envelope cannot mask the
// exact fields. Other dialects carry opaque as an independent wire field, so
// both opaque and the exact fields are charged.
func ReasoningPayloadBytes(rp *ReasoningPart) int {
	if rp == nil {
		return 0
	}
	n := len(rp.ID) + len(rp.Status) + len(rp.Text) + len(rp.Signature)
	exact := len(rp.Summary) + len(rp.Content) + len(rp.EncryptedContent)
	if NormalizeReasoningDialect(rp.Dialect) == ReasoningDialectOpenAIResponsesItemV1 {
		return n + max(len(rp.Opaque), exact)
	}
	return n + len(rp.Opaque) + exact
}

// ReasoningReplaySupport declares which historical reasoning dialects a backend candidate can replay.
type ReasoningReplaySupport struct {
	Dialects []ReasoningDialect
}
