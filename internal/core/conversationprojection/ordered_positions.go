package conversationprojection

import (
	"fmt"
	"sort"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// InjectedPosition is one projection-owned steering emission resolved to its
// trajectory position in a call.
type InjectedPosition struct {
	OverlayID       string
	TrajectoryIndex int
}

// OrderedInjectedPositions resolves every provenance entry to the trajectory
// position of its emission in the ordered call, in trajectory order.
//
// The call is the single explicit ordered projection result: candidate
// adaptation is the identity (see pkg/aipapi AdaptCallForCandidate), so no
// second adapted trajectory exists to resolve against. This resolves each
// entry's placement in the call with the same anchor rules
// VerifyOrderedProjection applies, and fails closed when an entry is missing,
// duplicated, reordered, or no longer at its resolved placement.
//
// Envelope-only calls (Items=nil, admitted only with a continuation parent)
// carry their emissions in the Instructions envelope; anchor resolution then
// scans that envelope region. Item-authority calls resolve anchors over the
// envelope-plus-items trajectory, mapping a tool-call anchor to the last
// contiguous answering tool result.
func OrderedInjectedPositions(call aipapi.Call, provenance []OverlayProvenance) ([]InjectedPosition, error) {
	if len(provenance) == 0 {
		return nil, nil
	}
	expectedPerID := make(map[MessageIdentity]int)
	for _, p := range provenance {
		expectedPerID[p.InjectedIdentity]++
	}
	type found struct {
		id      MessageIdentity
		trajIdx int
		isInstr bool
	}
	// Collect ordered steering occurrences in trajectory order.
	var orderedSteering []found
	anchors := newAnchorIndex(len(call.Instructions) + len(call.Items))
	for idx, m := range call.Instructions {
		id, err := MessageIdentityOf(m)
		anchors.add(idx, id, err)
		if err != nil {
			continue
		}
		if _, ok := expectedPerID[id]; ok {
			orderedSteering = append(orderedSteering, found{id: id, trajIdx: idx, isInstr: true})
		}
	}
	if call.HasItemAuthority() {
		originals, err := originalMessageIdentities(call.Items)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		for idx, it := range call.Items {
			grouped := it.MessageEnvelope != nil
			if id, ok := originals[idx]; ok {
				anchors.add(len(call.Instructions)+idx, id, nil)
			}
			if it.Kind != aipapi.ItemKindMessage {
				continue
			}
			id, err := ItemIdentityOf(it)
			if !grouped {
				anchors.add(len(call.Instructions)+idx, id, err)
			}
			if err != nil {
				continue
			}
			if _, ok := expectedPerID[id]; ok {
				orderedSteering = append(orderedSteering, found{id: id, trajIdx: len(call.Instructions) + idx})
			}
		}
	}
	// Check count per identity.
	countPerID := make(map[MessageIdentity]int)
	for _, f := range orderedSteering {
		countPerID[f.id]++
	}
	for id, exp := range expectedPerID {
		if countPerID[id] != exp {
			return nil, fmt.Errorf("%w: steering identity %s expected %d occurrences in ordered call, got %d", ErrProjectionFailed, id, exp, countPerID[id])
		}
	}
	// Match each provenance entry to its ordered occurrence. Provenance is
	// ordered by projection position; the ordered sequence preserves that
	// order, so both sort to the same pairing.
	sortedProv := append([]OverlayProvenance(nil), provenance...)
	sort.Slice(sortedProv, func(i, j int) bool {
		return sortedProv[i].InjectedTrajectoryIndex < sortedProv[j].InjectedTrajectoryIndex
	})
	sort.Slice(orderedSteering, func(i, j int) bool { return orderedSteering[i].trajIdx < orderedSteering[j].trajIdx })
	if len(sortedProv) != len(orderedSteering) {
		return nil, fmt.Errorf("%w: steering count mismatch after sort", ErrProjectionFailed)
	}
	out := make([]InjectedPosition, 0, len(sortedProv))
	for i, p := range sortedProv {
		f := orderedSteering[i]
		if f.id != p.InjectedIdentity {
			return nil, fmt.Errorf("%w: steering order mismatch at position %d: expected %s got %s", ErrProjectionFailed, i, p.InjectedIdentity, f.id)
		}
		// Verify placement matches provenance ResolvedKind/Anchor.
		switch p.ResolvedKind {
		case PlacementStablePrefix:
			// Item authority keeps the stable prefix among leading items; the
			// verifier historically accepts any item position, so nothing
			// stricter is proven here. Envelope-only authority collects
			// emissions from the instruction region only, so the region
			// holds by construction there.
			if !call.HasItemAuthority() && !f.isInstr {
				return nil, fmt.Errorf("%w: stable_prefix steering should be in instructions, got messages", ErrProjectionFailed)
			}
		case PlacementAfterMessage:
			// Should be immediately after its resolved placement point: the anchor
			// itself, or - when the anchor message carries tool calls - the last
			// contiguous tool-result message answering those calls, so a call is
			// never split from its result by the injected copy.
			if p.ResolvedAnchor == nil {
				return nil, fmt.Errorf("%w: after_message missing anchor", ErrProjectionFailed)
			}
			// Find anchor index in the ordered trajectory. For envelope-only
			// calls the index holds only envelope instructions, which are the
			// anchor's region.
			anchorIdx, foundAnchor, _ := anchors.resolve(*p.ResolvedAnchor)
			if foundAnchor && call.HasItemAuthority() && anchorIdx >= len(call.Instructions) {
				anchorIdx = len(call.Instructions) + afterOriginalMessageToolResultIndex(call.Items, anchorIdx-len(call.Instructions))
			}
			if !foundAnchor {
				return nil, fmt.Errorf("%w: anchor %s not found in ordered call", ErrProjectionFailed, p.ResolvedAnchor.String())
			}
			// Steering should be at the placement point index+1 plus offset for
			// SlotOrdinal among overlays sharing the same anchor.
			if f.trajIdx != anchorIdx+1 {
				if f.trajIdx <= anchorIdx {
					return nil, fmt.Errorf("%w: steering %s not after its placement point %s (anchor %d, steering %d)", ErrProjectionFailed, p.OverlayID, p.ResolvedAnchor.String(), anchorIdx, f.trajIdx)
				}
				offset := 0
				for _, q := range sortedProv {
					if q.ResolvedKind == PlacementAfterMessage && q.ResolvedAnchor != nil && *q.ResolvedAnchor == *p.ResolvedAnchor && q.SlotOrdinal < p.SlotOrdinal {
						offset++
					}
				}
				expectedIdx := anchorIdx + 1 + offset
				if f.trajIdx != expectedIdx {
					return nil, fmt.Errorf("%w: steering %s placement mismatch: expected %d got %d (anchor %d offset %d)", ErrProjectionFailed, p.OverlayID, expectedIdx, f.trajIdx, anchorIdx, offset)
				}
			}
		}
		out = append(out, InjectedPosition{OverlayID: p.OverlayID, TrajectoryIndex: f.trajIdx})
	}
	return out, nil
}
