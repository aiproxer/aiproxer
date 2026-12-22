package reasoningpreservation

import (
	"fmt"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// itemAssistantTurn is one contiguous model-authored ordered-item segment. Its
// projected message has the same non-reasoning part sequence the stream observer
// anchored, so artifacts created from the wire can match an item-authority
// history without rewriting that history's authority or item identities.
type itemAssistantTurn struct {
	start, end     int
	message        aipapi.Message
	anchor         [32]byte
	anchorable     bool
	partBoundaries []int
}

// assistantItemTurns groups contiguous model-authored items and projects each
// group into the assistant message shape ComputeAnchor and ClassifyAssistantTurns
// use. A group stops at the first user/tool-result item so a later client turn
// cannot be folded into the model turn that preceded it.
//
// A canonical item can carry content that has no anchor form (free-form tool
// argument text is valid UTF-8 but not a JSON document). Such a group stays in
// the result as unanchorable, so it classifies unmatched and never turns the
// whole call into a state error that drops the candidate.
func assistantItemTurns(items []aipapi.Item) []itemAssistantTurn {
	var turns []itemAssistantTurn
	for i := 0; i < len(items); {
		if !isAssistantItem(items[i]) {
			i++
			continue
		}
		turn := itemAssistantTurn{start: i, message: aipapi.Message{Role: aipapi.RoleAssistant}, anchorable: true}
		nonReasoning := 0
		for i < len(items) && isAssistantItem(items[i]) {
			parts, err := itemLegacyParts(items[i])
			if err != nil {
				turn.anchorable = false
			}
			turn.partBoundaries = append(turn.partBoundaries, nonReasoning)
			turn.message.Parts = append(turn.message.Parts, parts...)
			nonReasoning += countNonReasoningParts(parts)
			i++
		}
		turn.end = i
		turn.partBoundaries = append(turn.partBoundaries, nonReasoning)
		if turn.anchorable {
			anchor, err := ComputeAnchor(turn.message)
			if err != nil {
				turn.anchorable = false
			}
			turn.anchor = anchor
		}
		turns = append(turns, turn)
	}
	return turns
}

func isAssistantItem(item aipapi.Item) bool {
	switch item.Kind {
	case aipapi.ItemKindReasoning, aipapi.ItemKindToolCall:
		return true
	case aipapi.ItemKindMessage:
		return item.Role == aipapi.RoleAssistant
	default:
		return false
	}
}

func countNonReasoningParts(parts []aipapi.Part) int {
	n := 0
	for _, part := range parts {
		if part.Kind != aipapi.PartReasoning {
			n++
		}
	}
	return n
}

// itemLegacyParts maps one model-authored item to the legacy part sequence the
// stream observer would have produced for it. Returned reasoning payloads
// alias the item's ReasoningPart (borrowed pointers, read-only): callers
// must not mutate them; consumers that need to mutate clone first
// (DerivePlacementsFromParts, effectiveReasoningPart).
func itemLegacyParts(item aipapi.Item) ([]aipapi.Part, error) {
	switch item.Kind {
	case aipapi.ItemKindReasoning:
		if item.Reasoning == nil || item.Reasoning.Reasoning == nil {
			return nil, fmt.Errorf("%s: reasoning item has no payload", ID)
		}
		rp := item.Reasoning.Reasoning
		if rp.ID == "" && item.ID != "" {
			// Some clients carry the provider identity only on the
			// item. Backfill it into a shallow copy so lossy-echo ID
			// comparison sees the same identity the wire carried
			// without mutating the caller's item. The projected part
			// is consumed read-only: DerivePlacementsFromParts and
			// effectiveReasoningPart clone before any mutation.
			copied := *rp
			copied.ID = item.ID
			rp = &copied
		}
		return []aipapi.Part{{
			Kind:      aipapi.PartReasoning,
			Reasoning: rp,
		}}, nil
	case aipapi.ItemKindToolCall:
		if item.ToolCall == nil {
			return nil, fmt.Errorf("%s: tool call item has no payload", ID)
		}
		arguments := item.ToolCall.Arguments
		if arguments == "" {
			arguments = "{}"
		}
		return []aipapi.Part{{
			Kind:               aipapi.PartJSON,
			ToolCallID:         item.ToolCall.CallID,
			ToolName:           item.ToolCall.Name,
			Content:            jsoncodec.RawMessage(arguments),
			CustomTool:         item.ToolCall.CustomTool,
			ProviderToolItemID: item.ToolCall.ProviderItemID,
		}}, nil
	case aipapi.ItemKindMessage:
		parts := make([]aipapi.Part, 0, len(item.Content))
		for _, content := range item.Content {
			parts = append(parts, itemContentLegacyPart(content))
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("%s: item kind %q is not model-authored output", ID, item.Kind)
	}
}

func itemContentLegacyPart(content aipapi.ContentPart) aipapi.Part {
	switch content.Kind {
	case aipapi.ContentPartText:
		return aipapi.Part{Kind: aipapi.PartText, Text: content.Text, TextBlob: content.TextBlob}
	case aipapi.ContentPartRefusal:
		return aipapi.Part{Kind: aipapi.PartRefusal, Text: content.Refusal, TextBlob: content.RefusalBlob, ChatRefusalContent: content.ChatRefusalContent}
	case aipapi.ContentPartImageRef:
		part := aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: content.ImageRef, ImageMIME: content.ImageMIME}
		if content.Annotation != nil {
			part.Content = append(jsoncodec.RawMessage(nil), content.Annotation.Data...)
		}
		return part
	case aipapi.ContentPartFileRef:
		return aipapi.Part{
			Kind: aipapi.PartFileRef, FileRef: content.FileRef, FileMIME: content.FileMIME, FileName: content.FileName,
		}
	case aipapi.ContentPartReasoning:
		return aipapi.Part{
			Kind:      aipapi.PartReasoning,
			Reasoning: content.Reasoning,
		}
	case aipapi.ContentPartJSON:
		raw := jsoncodec.RawMessage(content.Text)
		if len(raw) == 0 && content.Annotation != nil {
			raw = append(jsoncodec.RawMessage(nil), content.Annotation.Data...)
		}
		return aipapi.Part{Kind: aipapi.PartJSON, Content: raw}
	case aipapi.ContentPartToolResult:
		return aipapi.Part{Kind: aipapi.PartToolResult, Text: content.Text, TextBlob: content.TextBlob}
	default:
		return aipapi.Part{Kind: aipapi.PartKind(content.Kind), Text: content.Text}
	}
}

func classifyItemTurns(turns []itemAssistantTurn, artifacts []TurnArtifact) ([]ClassifiedTurn, error) {
	anchored := make([]anchoredTurn, 0, len(turns))
	for _, turn := range turns {
		anchored = append(anchored, anchoredTurn{anchor: turn.anchor, anchorable: turn.anchorable, message: turn.message})
	}
	return classifyAnchoredTurns(anchored, artifacts)
}

func collectItemRestoreCandidates(call *aipapi.Call, artifacts []TurnArtifact, support aipapi.ReasoningReplaySupport) ([]ClassifiedTurn, []restoreCandidate, error) {
	turns := assistantItemTurns(call.Items)
	classified, err := classifyItemTurns(turns, artifacts)
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]TurnArtifact, len(artifacts))
	for _, artifact := range artifacts {
		byID[artifact.ID] = artifact
	}
	supported := nativeDialectSet(support)
	var candidates []restoreCandidate
	for i, turn := range turns {
		classification := classified[i]
		if classification.Classification != ClassMissing && classification.Classification != ClassLossyEcho {
			continue
		}
		artifact, ok := byID[classification.ArtifactID]
		if !ok {
			return nil, nil, fmt.Errorf("%s: missing artifact %q", ID, classification.ArtifactID)
		}
		candidates = append(candidates, restoreCandidate{
			ItemStart:      turn.start,
			ItemEnd:        turn.end,
			ItemBoundaries: turn.partBoundaries,
			Artifact:       artifact,
			ArtifactID:     classification.ArtifactID,
			Classification: classification.Classification,
			Unsupported:    artifactUnsupported(artifact, supported),
		})
	}
	return classified, candidates, nil
}

func insertItemPlacements(items []aipapi.Item, candidate restoreCandidate, placements []PlacedReasoning) ([]aipapi.Item, int, error) {
	groupLen := candidate.ItemEnd - candidate.ItemStart
	if candidate.ItemStart < 0 || candidate.ItemEnd > len(items) || candidate.ItemStart > candidate.ItemEnd {
		return nil, 0, fmt.Errorf("%s: invalid item restore range", ID)
	}
	if len(candidate.ItemBoundaries) != groupLen+1 {
		return nil, 0, fmt.Errorf("%s: invalid item restore boundaries", ID)
	}
	usedIDs := make(map[string]bool, len(items)+len(placements))
	for _, item := range items {
		usedIDs[item.ID] = true
	}
	inserts, restoredBytes, err := buildReasoningInserts(candidate.ItemBoundaries, placements, usedIDs)
	if err != nil {
		return nil, 0, err
	}
	out := make([]aipapi.Item, 0, len(items)+len(placements))
	out = append(out, items[:candidate.ItemStart]...)
	for i := 0; i <= groupLen; i++ {
		out = append(out, inserts[i]...)
		if i < groupLen {
			out = append(out, items[candidate.ItemStart+i])
		}
	}
	out = append(out, items[candidate.ItemEnd:]...)
	return out, restoredBytes, nil
}

// replaceItemPlacements upgrades a lossy-echo turn: the turn's existing
// reasoning (standalone reasoning items and embedded reasoning content
// parts) is removed from the attempt clone, then the artifact placements
// are inserted at their recorded boundaries through the same boundary
// machinery as a missing restore. Non-reasoning items and content are
// carried over unchanged; message items are copied with a fresh content
// slice before any embedded reasoning part is filtered out, so no shared
// slice is mutated. Item identities of removed reasoning items do not
// block re-insertion of the artifact's own identity.
func replaceItemPlacements(items []aipapi.Item, candidate restoreCandidate, placements []PlacedReasoning) ([]aipapi.Item, int, error) {
	if candidate.ItemStart < 0 || candidate.ItemEnd > len(items) || candidate.ItemStart > candidate.ItemEnd {
		return nil, 0, fmt.Errorf("%s: invalid item restore range", ID)
	}
	group := items[candidate.ItemStart:candidate.ItemEnd]
	cleaned := make([]aipapi.Item, 0, len(group))
	boundaries := make([]int, 0, len(group)+1)
	nonReasoning := 0
	for _, item := range group {
		if item.Kind == aipapi.ItemKindReasoning {
			continue
		}
		kept := item
		count := 0
		switch item.Kind {
		case aipapi.ItemKindMessage:
			if len(item.Content) == 0 {
				count = 0
				break
			}
			content := make([]aipapi.ContentPart, 0, len(item.Content))
			for _, cp := range item.Content {
				if cp.Kind == aipapi.ContentPartReasoning {
					continue
				}
				content = append(content, cp)
			}
			if len(content) == 0 {
				continue
			}
			kept.Content = content
			count = len(content)
		default:
			count = 1
		}
		boundaries = append(boundaries, nonReasoning)
		nonReasoning += count
		cleaned = append(cleaned, kept)
	}
	boundaries = append(boundaries, nonReasoning)
	usedIDs := make(map[string]bool, len(items)+len(placements))
	for i, item := range items {
		if i >= candidate.ItemStart && i < candidate.ItemEnd {
			continue
		}
		usedIDs[item.ID] = true
	}
	for _, item := range cleaned {
		usedIDs[item.ID] = true
	}
	inserts, restoredBytes, err := buildReasoningInserts(boundaries, placements, usedIDs)
	if err != nil {
		return nil, 0, err
	}
	out := make([]aipapi.Item, 0, len(items)+len(placements))
	out = append(out, items[:candidate.ItemStart]...)
	for i := 0; i <= len(cleaned); i++ {
		out = append(out, inserts[i]...)
		if i < len(cleaned) {
			out = append(out, cleaned[i])
		}
	}
	out = append(out, items[candidate.ItemEnd:]...)
	return out, restoredBytes, nil
}

func buildReasoningInserts(boundaries []int, placements []PlacedReasoning, usedIDs map[string]bool) (map[int][]aipapi.Item, int, error) {
	inserts := make(map[int][]aipapi.Item, len(placements))
	restoredBytes := 0
	for _, placement := range placements {
		if placement.Part.Kind != aipapi.PartReasoning || placement.Part.Reasoning == nil {
			return nil, 0, fmt.Errorf("%s: invalid placed reasoning", ID)
		}
		boundary := -1
		for i, count := range boundaries {
			if count == placement.BeforeNonReasoningPart {
				boundary = i
				break
			}
			if count > placement.BeforeNonReasoningPart {
				break
			}
		}
		if boundary < 0 {
			return nil, 0, fmt.Errorf("%s: reasoning placement falls inside one item", ID)
		}
		restored := clonePart(placement.Part).Reasoning
		id := restoreReasoningPart(restored)
		if id == "" && len(restored.Opaque) == 0 && len(restored.ID) <= aipapi.MaxItemReferenceIDBytes {
			// Carrier-only artifacts (no envelope to disagree) carry
			// their identity on the part; the restored standalone item
			// carries the same identity.
			id = restored.ID
		}
		if usedIDs[id] {
			id = ""
		}
		usedIDs[id] = true
		inserts[boundary] = append(inserts[boundary], aipapi.Item{
			Kind:   aipapi.ItemKindReasoning,
			ID:     id,
			Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{
				Reasoning: restored,
			},
		})
		restoredBytes += aipapi.ReasoningPayloadBytes(restored)
	}
	return inserts, restoredBytes, nil
}

// restoreReasoningPart backfills the canonical carriers of an exact
// OpenResponses envelope-carrying part from its envelope and returns the
// provider item identity the envelope carries, which is the same identity
// the client sees on the replayed wire item. Backfilling keeps a restored
// envelope-only artifact encodable on carrier-reading egress instead of
// failing the request encoder as envelope-only. Dialects without an item
// envelope carry no identity, and an envelope without a usable id keeps
// the item id-less: restore never invents an identity the provider did
// not emit. An envelope that does not canonize — or whose id cannot be
// an item reference — leaves the part unchanged: only canonized carriers
// are faithful, and partially backfilled carriers could split the
// item identity from the part identity.
func restoreReasoningPart(part *aipapi.ReasoningPart) string {
	if part == nil || len(part.Opaque) == 0 ||
		aipapi.NormalizeReasoningDialect(part.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return ""
	}
	_, carriers, err := openairesponsesitem.CanonizeReasoningItemOpaqueWithCarriers(part.Opaque)
	if err != nil {
		return ""
	}
	if len(carriers.ID) > aipapi.MaxItemReferenceIDBytes {
		return ""
	}
	carriers.ApplyTo(part)
	return carriers.ID
}
