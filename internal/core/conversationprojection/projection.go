package conversationprojection

import (
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func intPtr(i int) *int { v := i; return &v }

func checkedCapacity(parts ...int) (int, error) {
	total := 0
	for _, part := range parts {
		if part < 0 || total > math.MaxInt-part {
			return 0, ErrProjectionFailed
		}
		total += part
	}
	return total, nil
}

// FallbackEvidence records a deterministic stable-prefix fallback for a missing anchor.
type FallbackEvidence struct {
	OverlayID string        `json:"overlay_id"`
	Anchor    MessageAnchor `json:"anchor"`
}

// OverlayProvenance is deterministic request-local provenance for one injected overlay.
// It is derived solely from Snapshot + input call and is used by a later final-reassertion
// stage to recognize/rebuild/remove projection-owned steering instances without string heuristics.
// It does not affect MessageIdentityOf values or model-visible content.
// Injected* fields record the exact trajectory position of the injected copy for
// placement-aware reassertion without broad identity sweeps.
type OverlayProvenance struct {
	OverlayID        string          `json:"overlay_id"`
	Revision         uint64          `json:"revision"`
	SlotOrdinal      uint64          `json:"slot_ordinal"`
	ResolvedKind     PlacementKind   `json:"resolved_kind"`
	ResolvedAnchor   *MessageAnchor  `json:"resolved_anchor,omitempty"`
	InjectedIdentity MessageIdentity `json:"injected_identity"`
	// Exact injected position for placement-aware reassertion.
	InjectedAuthority       string `json:"injected_authority"`                // "item" or "envelope"
	InjectedItemIndex       int    `json:"injected_item_index,omitempty"`     // valid when authority == "item"
	InjectedEnvelopeIndex   *int   `json:"injected_envelope_index,omitempty"` // valid when authority == "envelope"
	InjectedTrajectoryIndex int    `json:"injected_trajectory_index"`
}

// MatchesMessage reports whether msg is the projection-owned copy for this provenance entry
// by semantic identity comparison. It is pure and uses no string-marker heuristics.
func (p OverlayProvenance) MatchesMessage(msg aipapi.Message) bool {
	id, err := MessageIdentityOf(msg)
	if err != nil {
		return false
	}
	return id == p.InjectedIdentity
}

// MatchesItem reports whether item is the projection-owned copy for this provenance entry.
func (p OverlayProvenance) MatchesItem(item aipapi.Item) bool {
	if item.Kind != aipapi.ItemKindMessage {
		return false
	}
	id, err := ItemIdentityOf(item)
	if err != nil {
		return false
	}
	return id == p.InjectedIdentity
}

// ProjectionEvidence captures bounded diagnostics for a successful projection.
type ProjectionEvidence struct {
	FilteredCount int                 `json:"filtered_count"`
	InjectedCount int                 `json:"injected_count"`
	Fallbacks     []FallbackEvidence  `json:"fallbacks,omitempty"`
	Provenance    []OverlayProvenance `json:"provenance,omitempty"`
}

// Project derives the backend-effective call from call and snap.
// It is pure, deterministic and never mutates the input call.
// Exclusion is applied first, then steering injection; result is validated.
//
// Project is the early-projection authority: it always resolves persisted anchors
// by exact identity and always applies the configured anchor-missing policy. It
// never carries a placement forward across an identity drift; only the final
// reassertion seam may do that, and only through projectWithLineage.
func Project(call aipapi.Call, snap Snapshot) (aipapi.Call, *ProjectionEvidence, error) {
	return ProjectWithMemo(nil, call, snap)
}

// ProjectWithMemo is Project with memo-backed atom identity derivation. The
// memo supplies identity bytes only for exactly framed current atoms; every
// snapshot, exclusion, steering and reassertion decision is evaluated fresh
// from call and snap. An empty NeverBackend and Steering view keeps the
// unhashed validation path and never consults the memo.
func validateOrdinaryTrajectory(call aipapi.Call) error {
	if call.Decision == nil && !call.HasItemAuthority() && len(call.Instructions) == 0 && call.PreviousResponseID == "" {
		if err := call.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		return fmt.Errorf("%w: empty ordinary trajectory", ErrProjectionFailed)
	}
	return nil
}

func ProjectWithMemo(m *IdentityMemo, call aipapi.Call, snap Snapshot) (aipapi.Call, *ProjectionEvidence, error) {
	if err := validateOrdinaryTrajectory(call); err != nil {
		return aipapi.Call{}, nil, err
	}
	// An empty never_backend set cannot exclude anything, and a snapshot without
	// steering has no anchor to resolve, so no phase of this projection can read a
	// trajectory identity. Validate the same normalized atoms without emitting
	// identity bytes where serialization cannot fail.
	if len(snap.NeverBackend) == 0 && len(snap.Steering) == 0 {
		return projectWithLineage(call, validateCall(call), snap, nil)
	}
	// Derive every trajectory identity once for the whole projection. Exclusion,
	// anchor resolution and the carried-anchor pass all consult the same
	// trajectory, so one derivation per element serves the entire projection.
	return projectWithLineage(call, identifyCallWithMemo(call, m), snap, nil)
}

// projectWithLineage is Project with an optional request-local set of carried
// anchors. A carried anchor is consulted ONLY for an after-message overlay whose
// stored anchor failed to resolve exactly, so exact identity-based resolution
// stays the normal path and the anchor-missing policy stays authoritative
// whenever lineage is unavailable or the carried anchor does not resolve either.
func projectWithLineage(call aipapi.Call, in projectionInput, snap Snapshot, carried carriedAnchors) (aipapi.Call, *ProjectionEvidence, error) {
	// in carries every trajectory identity the caller already derived, so the
	// exclusion, anchor-resolution and carried-anchor passes below look them up
	// instead of re-hashing the same trajectory three more times.
	if !in.itemAuthority {
		return aipapi.Call{}, nil, fmt.Errorf("%w: envelope trajectory is not an ordinary projection input", ErrProjectionFailed)
	}
	return projectItems(call, in.items, snap, carried)
}

type identityDeriver struct {
	message func(aipapi.Message) (MessageIdentity, error)
	item    func(aipapi.Item) (MessageIdentity, error)
}

// ResolveAfterIngressTailAnchor resolves the terminal forwardable user message
// in call (filtered by snap exclusions) to a MessageAnchor.
// It rejects if the terminal message is absent, not user, or not safe.
// It first establishes the concrete original terminal complete message boundary
// and rejects if that terminal's identity is in snapshot exclusions (never falls
// back to an earlier forwardable user).
func ResolveAfterIngressTailAnchor(call aipapi.Call, snap Snapshot) (MessageAnchor, error) {
	return resolveAfterIngressTailAnchor(call, snap, identityDeriver{message: MessageIdentityOf, item: ItemIdentityOf})
}

func resolveAfterIngressTailAnchor(call aipapi.Call, snap Snapshot, identify identityDeriver) (MessageAnchor, error) {
	exclusion := make(map[MessageIdentity]struct{}, len(snap.NeverBackend))
	for _, t := range snap.NeverBackend {
		exclusion[t.Identity] = struct{}{}
	}
	if call.HasItemAuthority() {
		return resolveItemTailAnchor(call.Items, exclusion, identify.item)
	}
	return resolveInstructionsTailAnchor(call.Instructions, exclusion, identify.message)
}

func resolveItemTailAnchor(items []aipapi.Item, exclusion map[MessageIdentity]struct{}, identify func(aipapi.Item) (MessageIdentity, error)) (MessageAnchor, error) {
	termIdx := -1
	for i, item := range slices.Backward(items) {
		if item.Kind == aipapi.ItemKindMessage {
			termIdx = i
			break
		}
	}
	if termIdx < 0 {
		return MessageAnchor{}, fmt.Errorf("%w: no forwardable message", ErrTerminalUserNotFound)
	}
	terminal := items[termIdx]
	termID, err := identify(terminal)
	if err != nil {
		return MessageAnchor{}, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
	}
	if _, excluded := exclusion[termID]; excluded {
		return MessageAnchor{}, fmt.Errorf("%w: terminal message is never_backend", ErrTerminalUserNotFound)
	}
	if terminal.Role != aipapi.RoleUser {
		return MessageAnchor{}, fmt.Errorf("%w: terminal is %q", ErrTerminalNotUser, terminal.Role)
	}

	removedIDs := make(map[string]struct{})
	occ := uint32(1)
	for _, it := range items[:termIdx] {
		if it.Kind != aipapi.ItemKindMessage {
			continue
		}
		id, err := identify(it)
		if err != nil {
			return MessageAnchor{}, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		if _, excluded := exclusion[id]; excluded {
			if it.ID != "" {
				removedIDs[it.ID] = struct{}{}
			}
			continue
		}
		if id == termID {
			occ++
		}
	}
	// The terminal is the last complete message and is not excluded. Only a
	// surviving non-message after it can invalidate the boundary.
	for _, it := range slices.Backward(items[termIdx+1:]) {
		if it.Kind == aipapi.ItemKindItemReference && it.Reference != nil {
			if _, removed := removedIDs[it.Reference.ID]; removed {
				continue
			}
		}
		return MessageAnchor{}, fmt.Errorf("%w: terminal %q item is not a safe user-message boundary", ErrTerminalNotUser, it.Kind)
	}
	anchor := MessageAnchor{Identity: termID, Occurrence: occ}
	if err := anchor.Validate(); err != nil {
		return MessageAnchor{}, err
	}
	return anchor, nil
}

func resolveInstructionsTailAnchor(instructions []aipapi.Message, exclusion map[MessageIdentity]struct{}, identify func(aipapi.Message) (MessageIdentity, error)) (MessageAnchor, error) {
	if len(instructions) == 0 {
		return MessageAnchor{}, fmt.Errorf("%w: empty forwardable trajectory", ErrTerminalUserNotFound)
	}
	terminal := instructions[len(instructions)-1]
	termID, err := identify(terminal)
	if err != nil {
		return MessageAnchor{}, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
	}
	if _, excluded := exclusion[termID]; excluded {
		return MessageAnchor{}, fmt.Errorf("%w: terminal message is never_backend", ErrTerminalUserNotFound)
	}
	if terminal.Role != aipapi.RoleUser {
		return MessageAnchor{}, fmt.Errorf("%w: terminal is %q", ErrTerminalNotUser, terminal.Role)
	}
	occ := uint32(1)
	for _, m := range instructions[:len(instructions)-1] {
		id, err := identify(m)
		if err != nil {
			return MessageAnchor{}, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		if id == termID {
			occ++
		}
	}
	anchor := MessageAnchor{Identity: termID, Occurrence: occ}
	if err := anchor.Validate(); err != nil {
		return MessageAnchor{}, err
	}
	return anchor, nil
}

// ---------------------------------------------------------------------------
// item authority projection
// ---------------------------------------------------------------------------

func projectItems(call aipapi.Call, in itemTrajectory, snap Snapshot, carried carriedAnchors) (aipapi.Call, *ProjectionEvidence, error) {
	filtered, count, err := excludeItems(in, snap.NeverBackend)
	if err != nil {
		return aipapi.Call{}, nil, err
	}
	return renderItems(call, filtered, count, snap, carried, false)
}

func excludeInstructions(instr identityTrajectory[aipapi.Message], tags []Tag) (identityTrajectory[aipapi.Message], int, error) {
	if len(tags) == 0 {
		if err := instr.firstErr(); err != nil {
			return identityTrajectory[aipapi.Message]{}, 0, fmt.Errorf("%w: invalid instruction message: %w", ErrProjectionFailed, err)
		}
		return instr, 0, nil
	}
	exclusion := make(map[MessageIdentity]struct{}, len(tags))
	for _, t := range tags {
		exclusion[t.Identity] = struct{}{}
	}
	filteredCount := 0
	kept := make([]bool, instr.len())
	for i := range instr.elems {
		id, err := instr.identity(i)
		if err != nil {
			return identityTrajectory[aipapi.Message]{}, 0, fmt.Errorf("%w: invalid instruction message: %w", ErrProjectionFailed, err)
		}
		if _, excluded := exclusion[id]; excluded {
			filteredCount++
			continue
		}
		kept[i] = true
	}
	return instr.retained(kept), filteredCount, nil
}

func excludeItems(in itemTrajectory, tags []Tag) (itemTrajectory, int, error) {
	instr, instructionCount, err := excludeInstructions(in.instr, tags)
	if err != nil {
		return itemTrajectory{}, 0, err
	}
	in.instr = instr
	if len(tags) == 0 {
		// Nothing can match an empty exclusion set, so the scan has no identity to
		// read; it still reports the first message item whose atom validation fails,
		// exactly where the identity scan reported it.
		if err := firstMessageErr(in); err != nil {
			return itemTrajectory{}, 0, fmt.Errorf("%w: invalid message item: %w", ErrProjectionFailed, err)
		}
		return in, 0, nil
	}
	exclusion := make(map[MessageIdentity]struct{}, len(tags))
	for _, t := range tags {
		exclusion[t.Identity] = struct{}{}
	}
	if err := firstMessageErr(in); err != nil {
		return itemTrajectory{}, 0, fmt.Errorf("%w: invalid message item: %w", ErrProjectionFailed, err)
	}
	filtered, count, err := excludeItemHistory(in, exclusion)
	return filtered, instructionCount + count, err
}

// excludeItemHistory shares atomic source-message exclusion and reference
// cleanup with final reassertion. Native items retain their individual domain.
func excludeItemHistory(in itemTrajectory, exclusion map[MessageIdentity]struct{}) (itemTrajectory, int, error) {
	originals, err := originalMessageIdentities(in.elems)
	if err != nil {
		return itemTrajectory{}, 0, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
	}
	filteredCount := 0
	removedIDs := make(map[string]struct{})
	removedCalls := make(map[string]struct{})
	kept := make([]bool, in.len())
	for i, it := range in.elems {
		kept[i] = true
		start := i
		var id MessageIdentity
		if envelope := it.MessageEnvelope; envelope != nil {
			var ok bool
			id, ok = originals[i]
			if !ok {
				continue
			}
			start = i + 1 - envelope.Count
		} else {
			if it.Kind != aipapi.ItemKindMessage {
				continue
			}
			var err error
			id, err = in.identity(i)
			if err != nil {
				continue
			}
		}
		if _, excluded := exclusion[id]; !excluded {
			continue
		}
		filteredCount++
		for j := start; j <= i; j++ {
			kept[j] = false
			if id := in.elems[j].ID; id != "" {
				removedIDs[id] = struct{}{}
			}
			if call := in.elems[j].ToolCall; in.elems[j].Kind == aipapi.ItemKindToolCall && call != nil {
				removedCalls[call.CallID] = struct{}{}
			}
		}
	}
	// Phase 2: dependency cleanup – drop item_reference targeting removed concrete IDs.
	filtered := in.retained(kept)
	invalidateUncorrelatedToolResults(filtered.elems, removedCalls)
	keptRef := make([]bool, filtered.len())
	for i := range filtered.elems {
		it := &filtered.elems[i]
		keptRef[i] = true
		if it.Kind == aipapi.ItemKindItemReference && it.Reference != nil {
			if _, removed := removedIDs[it.Reference.ID]; removed {
				keptRef[i] = false
			}
		}
	}
	return filtered.retained(keptRef), filteredCount, nil
}

// Removing a call withdraws correlation evidence from surviving sourced
// result groups, and so does a result whose call never appears in the
// surviving trajectory at all (mirroring ingress ordered decode, which
// marks a group unavailable when its result does not follow exactly one
// call): correlation that cannot be established must be marked
// unavailable instead of surfacing later as an orphan validation failure.
// retained owns the item slice after a removal; envelope pointers still
// belong to the input and must be copied before changing the group-wide flag.
func invalidateUncorrelatedToolResults(items []aipapi.Item, removedCalls map[string]struct{}) {
	survivingCalls := make(map[string]int)
	for _, item := range items {
		if item.Kind == aipapi.ItemKindToolCall && item.ToolCall != nil {
			survivingCalls[item.ToolCall.CallID]++
		}
	}
	for i, item := range items {
		envelope := item.MessageEnvelope
		if item.Kind != aipapi.ItemKindToolResult || item.ToolResult == nil || envelope == nil || envelope.ToolCorrelationUnavailable {
			continue
		}
		if _, removed := removedCalls[item.ToolResult.CallID]; !removed && survivingCalls[item.ToolResult.CallID] == 1 {
			continue
		}
		start := i - envelope.Index
		for j := start; j < start+envelope.Count; j++ {
			updated := *items[j].MessageEnvelope
			updated.ToolCorrelationUnavailable = true
			items[j].MessageEnvelope = &updated
		}
	}
}

func renderItems(call aipapi.Call, filtered itemTrajectory, filteredCount int, snap Snapshot, carried carriedAnchors, ownTrajectory bool) (aipapi.Call, *ProjectionEvidence, error) {
	// Phase 3: placements
	var stable []Overlay
	var after []Overlay
	for _, ov := range snap.Steering {
		if !ov.Active {
			continue
		}
		switch ov.Placement.Kind {
		case PlacementStablePrefix:
			stable = append(stable, ov)
		case PlacementAfterMessage:
			after = append(after, ov)
		default:
			return aipapi.Call{}, nil, fmt.Errorf("%w: unknown placement %q", ErrProjectionFailed, ov.Placement.Kind)
		}
	}
	sort.Slice(stable, func(i, j int) bool { return stable[i].SlotOrdinal < stable[j].SlotOrdinal })
	// Resolve after anchors
	type resolved struct {
		ov  Overlay
		idx int
		// anchor is the anchor this projection actually resolved for ov. It is the
		// stored anchor unless proven lineage supplies a missing or different boundary.
		// The stored anchor is never mutated.
		anchor *MessageAnchor
	}
	var resolvedAnchors []resolved
	var fallbackOverlays []Overlay
	var fallbacks []FallbackEvidence
	// Anchors resolve by lookup against the identities derived above, so each
	// overlay costs one map probe instead of a full re-derivation of the
	// trajectory. The index is pure lookup state, so it is only built when an
	// after-message overlay can query it.
	var anchors anchorIndex
	if len(after) > 0 {
		anchors = newItemViewAnchorIndex(filtered)
	}
	for _, ov := range after {
		if ov.Placement.Anchor == nil {
			return aipapi.Call{}, nil, fmt.Errorf("%w: overlay %s missing anchor", ErrProjectionFailed, ov.OverlayID)
		}
		idx, found, err := anchors.resolveItems(*ov.Placement.Anchor)
		if err != nil {
			return aipapi.Call{}, nil, fmt.Errorf("%w: overlay %s: %w", ErrProjectionFailed, ov.OverlayID, err)
		}
		effective := ov.Placement.Anchor
		// A carried anchor already proves the distinguishable original boundary.
		// A stored occurrence can still resolve at a different duplicate after a
		// rewrite; prefer the proof only for that conflict or a missing exact match.
		if carriedAnchor, ok := carried[ov.OverlayID]; ok {
			carriedIdx, carriedFound, carriedErr := anchors.resolveItems(carriedAnchor)
			if carriedErr != nil {
				return aipapi.Call{}, nil, fmt.Errorf("%w: overlay %s: %w", ErrProjectionFailed, ov.OverlayID, carriedErr)
			}
			if carriedFound && (!found || carriedIdx != idx) {
				idx, found = carriedIdx, true
				cp := carriedAnchor
				effective = &cp
			}
		}
		if !found {
			switch ov.AnchorMissingPolicy {
			case AnchorStablePrefixFallback:
				fallbackOverlays = append(fallbackOverlays, ov)
				fallbacks = append(fallbacks, FallbackEvidence{OverlayID: ov.OverlayID, Anchor: *ov.Placement.Anchor})
			case AnchorFailClosed:
				// Both sentinels stay in the chain: ErrAnchorMissing marks the
				// fail-closed policy and ErrAnchorNotFound names the unresolvable
				// anchor, which runtime observers classify separately.
				return aipapi.Call{}, nil, fmt.Errorf("%w: overlay %s anchor %s missing: %w", ErrAnchorMissing, ov.OverlayID, ov.Placement.Anchor.String(), ErrAnchorNotFound)
			default:
				return aipapi.Call{}, nil, fmt.Errorf("%w: unknown policy for overlay %s", ErrProjectionFailed, ov.OverlayID)
			}
		} else {
			if idx >= filtered.instr.len() {
				idx = filtered.instr.len() + afterOriginalMessageToolResultIndex(filtered.elems, idx-filtered.instr.len())
			}
			resolvedAnchors = append(resolvedAnchors, resolved{ov: ov, idx: idx, anchor: effective})
		}
	}
	// Merge fallbacks into stable and re-sort.
	if len(fallbackOverlays) > 0 {
		stable = append(stable, fallbackOverlays...)
		sort.Slice(stable, func(i, j int) bool { return stable[i].SlotOrdinal < stable[j].SlotOrdinal })
	}
	// Sort resolved by target index asc, then slot ordinal asc
	sort.Slice(resolvedAnchors, func(i, j int) bool {
		if resolvedAnchors[i].idx != resolvedAnchors[j].idx {
			return resolvedAnchors[i].idx < resolvedAnchors[j].idx
		}
		return resolvedAnchors[i].ov.SlotOrdinal < resolvedAnchors[j].ov.SlotOrdinal
	})

	envelopeLen := filtered.instr.len()
	leading := leadingInstructionItemCount(filtered.elems)
	// Build map from idx to list of overlays (in order)
	afterByIdx := make(map[int][]Overlay)
	for _, r := range resolvedAnchors {
		afterByIdx[r.idx] = append(afterByIdx[r.idx], r.ov)
	}
	// Assemble final items deterministically and record exact injected positions
	// without relying on synthetic ID string markers. Provenance indices are
	// derived solely from placement logic (Snapshot + input) and are not
	// part of the model-visible content identity.
	finalCapacity, err := checkedCapacity(filtered.len(), len(stable), len(resolvedAnchors))
	if err != nil {
		return aipapi.Call{}, nil, fmt.Errorf("%w: projected item capacity overflow", err)
	}
	provenanceCapacity, err := checkedCapacity(len(stable), len(resolvedAnchors))
	if err != nil {
		return aipapi.Call{}, nil, fmt.Errorf("%w: projection provenance capacity overflow", err)
	}
	final := make([]aipapi.Item, 0, finalCapacity)
	provIndex := make(map[string]int, provenanceCapacity)
	instructionProvIndex := make(map[string]int)
	var finalInstr []aipapi.Message
	if envelopeLen > 0 {
		finalInstr = make([]aipapi.Message, 0, envelopeLen)
	}
	for i, msg := range filtered.instr.elems {
		finalInstr = append(finalInstr, msg)
		for _, ov := range afterByIdx[i] {
			instructionProvIndex[ov.OverlayID] = len(finalInstr)
			finalInstr = append(finalInstr, overlayToMessage(ov))
		}
	}
	// prefix region with interleaved after anchors that fall inside prefix
	for i := range leading {
		final = append(final, filtered.elems[i])
		if ovs, ok := afterByIdx[envelopeLen+i]; ok {
			for _, ov := range ovs {
				provIndex[ov.OverlayID] = len(final)
				final = append(final, overlayToItem(ov))
			}
		}
	}
	// stable prefix region (deterministic SlotOrdinal order)
	for _, ov := range stable {
		provIndex[ov.OverlayID] = len(final)
		final = append(final, overlayToItem(ov))
	}
	// history region with after injections
	for i := leading; i < filtered.len(); i++ {
		final = append(final, filtered.elems[i])
		if ovs, ok := afterByIdx[envelopeLen+i]; ok {
			for _, ov := range ovs {
				provIndex[ov.OverlayID] = len(final)
				final = append(final, overlayToItem(ov))
			}
		}
	}

	hadItems := call.Items != nil
	call.Instructions = finalInstr
	var out aipapi.Call
	if ownTrajectory {
		call.Items = final
		out = cloneProjectionView(call)
		if len(final) == 0 && hadItems {
			out.Items = []aipapi.Item{}
		}
		if len(final) == 0 && !hadItems {
			out.Items = nil
		}
	} else {
		// final replaces Items wholesale, so cloning the input trajectory
		// would deep-copy every item only to discard it. Clear Items on the
		// local copy first; final elements already share the input items'
		// payloads, exactly as the previous clone-then-replace produced.
		call.Items = nil
		out = aipapi.CloneCall(call)
		out.Items = final
		if len(final) == 0 && !hadItems {
			out.Items = nil
		}
	}

	if err := out.Validate(); err != nil {
		return aipapi.Call{}, nil, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
	}
	// Deterministic provenance: derived solely from Snapshot + input, with exact injected positions.
	provenance := make([]OverlayProvenance, 0, provenanceCapacity)
	for _, ov := range stable {
		idx := provIndex[ov.OverlayID]
		// provIndex always present for stable; fallback to -1 only on invariant breach
		if _, ok := provIndex[ov.OverlayID]; !ok {
			idx = -1
		}
		provenance = append(provenance, OverlayProvenance{
			OverlayID:               ov.OverlayID,
			Revision:                ov.Revision,
			SlotOrdinal:             ov.SlotOrdinal,
			ResolvedKind:            PlacementStablePrefix,
			ResolvedAnchor:          nil,
			InjectedIdentity:        overlayInjectedIdentity(ov),
			InjectedAuthority:       "item",
			InjectedItemIndex:       idx,
			InjectedTrajectoryIndex: len(finalInstr) + idx,
		})
	}
	for _, r := range resolvedAnchors {
		idx := provIndex[r.ov.OverlayID]
		if _, ok := provIndex[r.ov.OverlayID]; !ok {
			idx = -1
		}
		var cp *MessageAnchor
		if r.anchor != nil {
			tmp := *r.anchor
			cp = &tmp
		}
		p := OverlayProvenance{
			OverlayID:               r.ov.OverlayID,
			Revision:                r.ov.Revision,
			SlotOrdinal:             r.ov.SlotOrdinal,
			ResolvedKind:            PlacementAfterMessage,
			ResolvedAnchor:          cp,
			InjectedIdentity:        overlayInjectedIdentity(r.ov),
			InjectedAuthority:       "item",
			InjectedItemIndex:       idx,
			InjectedTrajectoryIndex: len(finalInstr) + idx,
		}
		if instructionIdx, ok := instructionProvIndex[r.ov.OverlayID]; ok {
			p.InjectedAuthority = "envelope"
			p.InjectedItemIndex = 0
			p.InjectedEnvelopeIndex = intPtr(instructionIdx)
			p.InjectedTrajectoryIndex = instructionIdx
		}
		provenance = append(provenance, p)
	}
	sort.Slice(provenance, func(i, j int) bool { return provenance[i].SlotOrdinal < provenance[j].SlotOrdinal })
	evidence := &ProjectionEvidence{
		FilteredCount: filteredCount,
		InjectedCount: provenanceCapacity,
		Fallbacks:     fallbacks,
		Provenance:    provenance,
	}
	return out, evidence, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func leadingInstructionItemCount(items []aipapi.Item) int {
	count := 0
	for _, it := range items {
		if it.Kind != aipapi.ItemKindMessage {
			break
		}
		if it.Role == aipapi.RoleSystem || it.Role == aipapi.RoleDeveloper {
			count++
		} else {
			break
		}
	}
	return count
}

func overlayToItem(ov Overlay) aipapi.Item {
	text := ov.Message.Text
	role := ov.Message.Role
	if role == "" {
		role = aipapi.RoleSystem
	}
	return aipapi.Item{
		Kind:   aipapi.ItemKindMessage,
		ID:     "aip-steering-" + ov.OverlayID,
		Status: aipapi.ItemStatusCompleted,
		Role:   role,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: text},
		},
	}
}

func overlayToMessage(ov Overlay) aipapi.Message {
	text := ov.Message.Text
	role := ov.Message.Role
	if role == "" {
		role = aipapi.RoleSystem
	}
	return aipapi.Message{
		Role:  role,
		Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text}},
	}
}

func overlayInjectedIdentity(ov Overlay) MessageIdentity {
	msg := overlayToMessage(ov)
	id, err := MessageIdentityOf(msg)
	if err != nil {
		// Overlay validation ensures valid role/text; panic on invariant breach.
		panic(fmt.Sprintf("conversationview: overlay %s identity: %v", ov.OverlayID, err))
	}
	return id
}

func resolveAnchorInItems(items []aipapi.Item, anchor MessageAnchor) (int, bool, error) {
	if err := anchor.Validate(); err != nil {
		return -1, false, err
	}
	counts := make(map[MessageIdentity]uint32)
	for i, it := range items {
		if it.Kind != aipapi.ItemKindMessage {
			continue
		}
		id, err := ItemIdentityOf(it)
		if err != nil {
			return -1, false, err
		}
		counts[id]++
		if id == anchor.Identity && counts[id] == anchor.Occurrence {
			return i, true, nil
		}
	}
	return -1, false, nil
}

// FilterNeverBackend returns a deep clone of call with all never_backend messages removed
// (including dangling item_reference cleanup) but without injecting steering.
// It is used to derive the filtered baseline for placement-aware reassertion.
func FilterNeverBackend(call aipapi.Call, snap Snapshot) (aipapi.Call, error) {
	return filterNeverBackend(nil, call, snap)
}

// FilterNeverBackendWithMemo is FilterNeverBackend with memo-backed atom
// identity derivation, under the same fresh-snapshot contract as ProjectWithMemo.
func FilterNeverBackendWithMemo(m *IdentityMemo, call aipapi.Call, snap Snapshot) (aipapi.Call, error) {
	return filterNeverBackend(m, call, snap)
}

func filterNeverBackend(m *IdentityMemo, call aipapi.Call, snap Snapshot) (aipapi.Call, error) {
	filteredSnap := Snapshot{
		StateRevision: snap.StateRevision,
		NeverBackend:  snap.NeverBackend,
		Steering:      nil,
	}
	out, _, err := ProjectWithMemo(m, call, filteredSnap)
	return out, err
}
