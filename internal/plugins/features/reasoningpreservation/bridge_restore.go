package reasoningpreservation

import (
	"slices"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// restoreBridge is one cross-dialect conversion a candidate declares
// through its replay support: when target is supported, the source
// dialects are declared only because the backend converts them with
// convert at execution. Admission evaluates that declaration on the
// client call, whose reasoning was stripped, so it cannot vouch for a
// stored artifact; restore runs the same converter over the artifact
// itself instead of inserting the source dialect verbatim.
type restoreBridge struct {
	target  aipapi.ReasoningDialect
	sources []aipapi.ReasoningDialect
	convert func(*aipapi.ReasoningPart) (*aipapi.ReasoningPart, error)
	// lossy marks a plaintext-only conversion that drops the source
	// item identity and structure; it is reported as text_bridged.
	lossy bool
}

// restoreBridges lists the execution bridges in preference order: the
// exact-field openresponses->responses bridge (#2886) ahead of the
// plaintext chat bridge (#3402). Preference is across candidates, not
// within one: declarations are single-flavor (a Chat candidate lists
// Responses/OpenResponses only as bridgeable sources, a Responses
// candidate lists OpenResponses only as its bridge source), and
// nativeDialectSet below strips each declared bridge's sources, so at
// most one bridge target stays native per candidate. An openresponses
// artifact therefore restores in exact Responses form on a Responses
// candidate and as lossy chat plaintext on a Chat candidate.
var restoreBridges = []restoreBridge{
	{
		target:  aipapi.ReasoningDialectOpenAIResponsesItemV1,
		sources: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenResponsesItemV1},
		convert: func(rp *aipapi.ReasoningPart) (*aipapi.ReasoningPart, error) {
			// Restored placements are inserted as completed standalone
			// items; the status hint matches what the execution bridge
			// would derive from that item.
			return openairesponsesitem.BridgeOpenResponsesReasoningPart(rp, "", string(aipapi.ItemStatusCompleted))
		},
	},
	{
		target:  aipapi.ReasoningDialectOpenAIChatTextV1,
		sources: chatreasoning.BridgeableDialects(),
		convert: chatreasoning.BridgeReasoningPartToChat,
		lossy:   true,
	},
}

// nativeDialectSet returns the candidate dialects restore and
// compression poll/selection may treat as native (verbatim) support:
// the declared dialects minus every source of a bridge whose target is
// declared. A dialect that is one bridge's target and another's source
// (Responses) is stripped when the Chat target is declared: single-flavor
// declarations list it only as a bridgeable source there. Foreign
// placements must convert through restorePlacementsForSupport or fail
// unrepresentable.
func nativeDialectSet(support aipapi.ReasoningReplaySupport) map[aipapi.ReasoningDialect]struct{} {
	supported := dialectSet(support.Dialects)
	for _, b := range restoreBridges {
		if _, ok := supported[b.target]; !ok {
			continue
		}
		for _, d := range b.sources {
			delete(supported, d)
		}
	}
	return supported
}

// restorePlacementsForSupport returns the placements to insert for a
// candidate with the given native dialect support: natively supported
// placements verbatim, foreign placements converted by the first
// declared bridge accepting their dialect (capsule-bearing or otherwise
// unbridgeable parts fail closed in the converter and never cross), the
// number of lossy text conversions, and false when any placement is
// neither. Conversion runs here, at insertion time, over the artifact
// the candidate actually carries, so ephemeral compression views keep
// their substituted text for native placements. Restore placements are
// assistant-turn placements by construction (collectItemRestoreCandidates
// only yields placements anchored to assistant turns and inserts them as
// standalone reasoning items), so tool-result reasoning locations — which
// the whole-call chat bridge rejects — never arise here and are
// deliberately not re-checked. The whole-call reasoning-bytes ceiling is
// enforced by the caller over every candidate's resolved placements.
func restorePlacementsForSupport(placements []PlacedReasoning, supported map[aipapi.ReasoningDialect]struct{}) ([]PlacedReasoning, int, bool) {
	out := make([]PlacedReasoning, len(placements))
	lossy := 0
	for i, placement := range placements {
		rp := placement.Part.Reasoning
		if placement.Part.Kind != aipapi.PartReasoning || rp == nil {
			// Mirrors artifactUnsupported's skip: artifact validation
			// rejects such placements before restore, and insertion
			// surfaces any survivor as a state error, as before.
			out[i] = placement
			continue
		}
		dialect := aipapi.NormalizeReasoningDialect(rp.Dialect)
		if _, ok := supported[dialect]; ok {
			out[i] = placement
			continue
		}
		bridge, ok := bridgeFor(dialect, supported)
		if !ok {
			return nil, 0, false
		}
		converted, err := bridge.convert(rp)
		if err != nil || converted == nil {
			return nil, 0, false
		}
		if bridge.lossy {
			lossy++
		}
		// Shallow Part copy suffices: only the Reasoning pointer is
		// replaced, and the source placement value is not mutated.
		part := placement.Part
		part.Reasoning = converted
		out[i] = PlacedReasoning{
			BeforeNonReasoningPart: placement.BeforeNonReasoningPart,
			Part:                   part,
		}
	}
	return out, lossy, true
}

func bridgeFor(dialect aipapi.ReasoningDialect, supported map[aipapi.ReasoningDialect]struct{}) (restoreBridge, bool) {
	for _, b := range restoreBridges {
		if _, ok := supported[b.target]; ok && slices.Contains(b.sources, dialect) {
			return b, true
		}
	}
	return restoreBridge{}, false
}
