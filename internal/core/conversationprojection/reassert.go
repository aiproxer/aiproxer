package conversationprojection

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Reassert restores the frozen conversation view after late attempt/candidate/interleaved transforms.
// It is pure and uses no store read. It removes any reintroduced never_backend messages and
// ensures each active overlay in snap is present exactly once at its frozen placement
// (rebuild via Project). It handles late calls that are already based on the projected baseline
// by stripping existing projection-owned copies (identified via placement-aware provenance) before
// re-projecting, to avoid duplicate injection. Identity collisions are handled by using
// exact injected trajectory positions (InjectedTrajectoryIndex / InjectedItemIndex / InjectedLegacy*)
// plus anchor/slot order, preserving legitimate same role/text messages. If ambiguity remains
// (multiple identical copies indistinguishable), it fails closed rather than silently deleting.
// FilteredBaseline is the frozen filtered call (without never_backend, without steering) carried
// from early projection; when provided it is used to distinguish legitimate user collisions from
// duplicate steering. If empty, it is derived on the fly.
//
// Transform-stable carry-forward. A backend-only content rewrite performed after early
// projection can change the identity the frozen after-message anchor names even though the
// complete-message trajectory is unchanged, because MessageIdentityOf hashes normalized
// semantic content. When that happens Reassert proves a one-to-one structural lineage from the
// supplied frozen FilteredBaseline to the cleaned call and re-injects the overlay at the same
// logical boundary. A stored occurrence may still resolve at a different duplicate
// after the rewrite; the proven boundary takes precedence only in that conflict or
// when exact resolution fails. Matching boundaries keep stored evidence.
// The proof never reads the conversation-view store, and identity equality is
// deliberately not part of it: a rewrite of the anchored payload always drifts that identity, so
// an identity-equality proof would refuse every legitimate rewrite, while identity is also weaker
// than the structural proof because the normalized atom drops several stable identities. Any
// insertion, deletion, reorder, role/kind change, stable-ID or reference change, or
// authority/partition change refuses the proof outright; in those cases the stored anchor still
// drives exact resolution and the configured anchor-missing policy remains authoritative.
// MessageIdentityOf, the stored MessageAnchor{Identity, Occurrence}, persistence, overlay
// lifecycle, and the anchor-missing/fallback policy are all unchanged by this path.
func Reassert(call aipapi.Call, snap Snapshot, provenance []OverlayProvenance, filteredBaseline aipapi.Call) (aipapi.Call, *ProjectionEvidence, error) {
	return reassertWithMemo(nil, call, snap, provenance, filteredBaseline)
}

// ReassertWithMemo is Reassert with memo-backed atom identity derivation.
// The memo supplies identity bytes only; the frozen snapshot revision,
// provenance removal, never_backend filtering and lineage proofs all
// evaluate the current call and snapshot fresh.
func ReassertWithMemo(m *IdentityMemo, call aipapi.Call, snap Snapshot, provenance []OverlayProvenance, filteredBaseline aipapi.Call) (aipapi.Call, *ProjectionEvidence, error) {
	return reassertWithMemo(m, call, snap, provenance, filteredBaseline)
}

func reassertWithMemo(m *IdentityMemo, call aipapi.Call, snap Snapshot, provenance []OverlayProvenance, filteredBaseline aipapi.Call) (aipapi.Call, *ProjectionEvidence, error) {
	// Derive provenance if empty but snap has steering (fallback).
	if len(provenance) == 0 && len(snap.Steering) > 0 {
		// Projection reads its input and returns a fresh call, so the frozen
		// baseline can be projected without cloning it first.
		var base aipapi.Call
		if filteredBaseline.Messages != nil || filteredBaseline.Instructions != nil || filteredBaseline.Items != nil {
			base = filteredBaseline
		} else {
			fb, err := filterNeverBackend(m, call, snap)
			if err != nil {
				return aipapi.Call{}, nil, err
			}
			base = fb
		}
		_, ev2, err := ProjectWithMemo(m, base, snap)
		if err != nil {
			return aipapi.Call{}, nil, err
		}
		provenance = ev2.Provenance
	}
	if len(snap.NeverBackend) == 0 && len(provenance) == 0 {
		if err := call.Validate(); err != nil {
			return aipapi.Call{}, nil, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		return call, &ProjectionEvidence{}, nil
	}
	cleaned := aipapi.CloneCall(call)
	// Every pass below compares the same two trajectories against the same
	// provisioning identities. Derive each element's identity once here and carry
	// the table through the passes; re-deriving it per pass is what made this one
	// Reassert hash the whole history up to seven times.
	cleanedIn := identifyCallWithMemo(cleaned, m)
	// If filteredBaseline not provided, derive it for collision disambiguation.
	hasFiltered := false
	// hasFrozenBaseline records that the caller supplied the request-local frozen
	// filtered baseline it froze at early projection. Only that pre-rewrite evidence
	// can support transform-stable carry-forward; a baseline derived on the fly from
	// the already-rewritten call carries no lineage information at all.
	hasFrozenBaseline := len(filteredBaseline.Instructions) > 0 || len(filteredBaseline.Messages) > 0 || len(filteredBaseline.Items) > 0
	var frozenIn projectionInput
	if hasFrozenBaseline {
		// The baseline is only read: no pass mutates it, and Project/A are pure.
		frozenIn = identifyCallWithMemo(filteredBaseline, m)
		hasFiltered = true
	} else {
		fbIn, err := filteredFromIdentities(cleanedIn, snap.NeverBackend)
		if err == nil {
			candidate := cleaned
			fbIn.applyTo(&candidate)
			if candidate.Validate() == nil {
				frozenIn = fbIn
				hasFiltered = true
			}
		}
	}
	// Build maps for quick lookup.
	neverSet := make(map[MessageIdentity]struct{}, len(snap.NeverBackend))
	for _, t := range snap.NeverBackend {
		neverSet[t.Identity] = struct{}{}
	}
	var err error
	cleanedIn, err = cleanReassertInput(cleanedIn, frozenIn, provenance, hasFiltered, neverSet)
	if err != nil {
		return aipapi.Call{}, nil, err
	}
	cleanedIn.applyTo(&cleaned)
	// Only the request-local frozen baseline can prove lineage: a baseline derived
	// above from the already-rewritten call carries no pre-rewrite evidence.
	lineageBase := projectionInput{}
	if hasFrozenBaseline {
		lineageBase = frozenIn
	}
	// Transform-stable carry-forward supplies a request-local anchor when the stored
	// anchor stopped resolving or resolves at a different duplicate after a rewrite.
	// Exact resolution remains authoritative without proof or on a matching boundary.
	// The carried anchor exists
	// only when the FROZEN filtered baseline and the cleaned trajectory prove a
	// one-to-one structural lineage, and it is never derived from a conversation-view
	// store read. never_backend filtering and projection-owned overlay removal above
	// are already applied and are not bypassed here.
	out, ev, err := projectWithLineage(cleaned, cleanedIn, snap, carriedAnchorsForReassert(snap, provenance, lineageBase, cleanedIn))
	if err != nil {
		return aipapi.Call{}, nil, err
	}
	if err := out.Validate(); err != nil {
		return aipapi.Call{}, nil, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
	}
	return out, ev, nil
}

// cleanReassertInput reuses the existing region-aware legacy phases for the
// envelope and the item phases for history. Neither region can claim a matching
// occurrence from the other.
func cleanReassertInput(cleanedIn, frozenIn projectionInput, provenance []OverlayProvenance, hasFiltered bool, neverSet map[MessageIdentity]struct{}) (projectionInput, error) {
	if cleanedIn.itemAuthority && (cleanedIn.items.instr.len() > 0 || (frozenIn.itemAuthority && frozenIn.items.instr.len() > 0)) {
		var envelopeProv, historyProv []OverlayProvenance
		for _, p := range provenance {
			if p.InjectedAuthority == "legacy" && p.InjectedLegacyIsInstruction != nil && *p.InjectedLegacyIsInstruction {
				envelopeProv = append(envelopeProv, p)
			} else {
				historyProv = append(historyProv, p)
			}
		}
		frozenInstr := frozenIn.legacy.instr
		if frozenIn.itemAuthority {
			frozenInstr = frozenIn.items.instr
		}
		envelope, err := cleanReassertInput(
			projectionInput{legacy: legacyTrajectory{instr: cleanedIn.items.instr}},
			projectionInput{legacy: legacyTrajectory{instr: frozenInstr}},
			envelopeProv, hasFiltered, neverSet,
		)
		if err != nil {
			return projectionInput{}, err
		}
		cleanedIn.items.instr = envelope.legacy.instr
		provenance = historyProv
	}
	// Fail-closed on same-slice, same-identity collision with extra duplicates
	// that would require ambiguous position heuristic. If a prov identity collides
	// with legitimate (filteredCount>0) and late contains more than the expected
	// total (filtered + prov), the position heuristic could select legitimate
	// instead of the owned copy. Fail closed rather than risk user data loss.
	if hasFiltered && len(provenance) > 0 {
		if err := failClosedOnAmbiguousSameSliceCollision(cleanedIn, frozenIn, provenance); err != nil {
			return projectionInput{}, err
		}
	}
	// Placement-aware removal of provenance-owned steering.
	if len(provenance) > 0 {
		cleanedIn = reassertRemoveProvenance(cleanedIn, frozenIn, provenance, hasFiltered)
	}
	// Remove reintroduced never_backend (any remaining with that identity).
	if len(neverSet) > 0 {
		var err error
		cleanedIn, err = filterByNeverSet(cleanedIn, neverSet)
		if err != nil {
			return projectionInput{}, err
		}
	}
	// After expected provenance removal, check for remaining duplicates vs legitimate user.
	// For each distinct prov identity, compare remaining count in cleaned vs expected user count in filtered.
	if hasFiltered && len(provenance) > 0 {
		if err := checkRemainingProvIdentities(cleanedIn, frozenIn, provenance); err != nil {
			return projectionInput{}, err
		}
		// Remove any remaining extra prov identities that are duplicates (beyond legitimate user count).
		cleanedIn = removeExtraProvIdentities(cleanedIn, frozenIn, provenance)
	}

	return cleanedIn, nil
}

func carriedAnchorsForReassert(snap Snapshot, provenance []OverlayProvenance, frozenIn, cleanedIn projectionInput) carriedAnchors {
	if !frozenIn.traversable() || !cleanedIn.traversable() {
		return nil
	}
	if !frozenIn.itemAuthority || !cleanedIn.itemAuthority || (frozenIn.items.instr.len() == 0 && cleanedIn.items.instr.len() == 0) {
		return deriveCarriedAnchors(snap, provenance, frozenIn, cleanedIn)
	}
	// The existing proofs retain their own regions. Both must prove the whole
	// shape before either may carry a boundary; envelope duplicates must not
	// become distinguishable through synthesized item IDs.
	frozenEnvelope := projectionInput{legacy: legacyTrajectory{instr: frozenIn.items.instr}}
	cleanedEnvelope := projectionInput{legacy: legacyTrajectory{instr: cleanedIn.items.instr}}
	if _, ok := proveTrajectoryLineage(frozenEnvelope, cleanedEnvelope); !ok {
		return nil
	}
	historyLineage, ok := proveTrajectoryLineage(frozenIn, cleanedIn)
	if !ok {
		return nil
	}
	counts := [2]map[MessageIdentity]uint32{}
	for region, instr := range []identityTrajectory[aipapi.Message]{frozenIn.items.instr, cleanedIn.items.instr} {
		counts[region] = make(map[MessageIdentity]uint32)
		for i := range instr.elems {
			id, err := instr.identity(i)
			if err != nil {
				return nil
			}
			counts[region][id]++
		}
	}
	early := make(map[string]OverlayProvenance, len(provenance))
	for _, p := range provenance {
		early[p.OverlayID] = p
	}
	envelopeSnap := snap
	envelopeSnap.Steering = nil
	out := make(carriedAnchors)
	anchors := newItemViewAnchorIndex(frozenIn.items)
	for _, ov := range snap.Steering {
		if !ov.Active || ov.Placement.Kind != PlacementAfterMessage || ov.Placement.Anchor == nil {
			continue
		}
		pos, found, err := anchors.resolveItems(*ov.Placement.Anchor)
		if err != nil || !found {
			continue
		}
		if pos < frozenIn.items.instr.len() {
			envelopeSnap.Steering = append(envelopeSnap.Steering, ov)
			continue
		}
		// Translate only the occurrence ordinal, not the identity or position.
		// The history proof then sees exactly its pre-envelope anchor domain.
		p, ok := early[ov.OverlayID]
		if !ok || p.ResolvedAnchor == nil || *p.ResolvedAnchor != *ov.Placement.Anchor {
			continue
		}
		adjusted := *ov.Placement.Anchor
		adjusted.Occurrence -= counts[0][adjusted.Identity]
		slot, ok := historyLineage.frozenSlot(frozenIn, adjusted)
		if !ok {
			continue
		}
		anchor, ok := historyLineage.currentAnchorAt(cleanedIn, slot)
		if !ok {
			continue
		}
		anchor.Occurrence += counts[1][anchor.Identity]
		if anchor != *ov.Placement.Anchor {
			out[ov.OverlayID] = anchor
		}
	}
	for overlayID, anchor := range deriveCarriedAnchors(envelopeSnap, provenance, frozenEnvelope, cleanedEnvelope) {
		out[overlayID] = anchor
	}
	return out
}

// VerifyAdaptationPreservesProjection checks that adaptedCall still satisfies full projection:
// - never_backend absent
// - steering exact count per identity, SlotOrdinal order, and same resolved placement (stable prefix / after anchor)
// - moved-tail/reordered steering rejects.
func VerifyAdaptationPreservesProjection(reasserted, adapted aipapi.Call, snap Snapshot, provenance []OverlayProvenance) error {
	_, err := VerifyAdaptationPreservesProjectionWithPositions(reasserted, adapted, snap, provenance)
	return err
}

// VerifyAdaptationPreservesProjectionWithPositions performs the same checks as
// VerifyAdaptationPreservesProjection and returns the adapted trajectory
// positions of the injected entries. Callers that need positional evidence use
// this single pass instead of verifying and then rescanning the call.
func VerifyAdaptationPreservesProjectionWithPositions(reasserted, adapted aipapi.Call, snap Snapshot, provenance []OverlayProvenance) ([]InjectedPosition, error) {
	if len(provenance) == 0 && len(snap.NeverBackend) == 0 && len(snap.Steering) == 0 {
		return nil, nil
	}
	// Check never_backend absent
	neverSet := make(map[MessageIdentity]struct{}, len(snap.NeverBackend))
	for _, t := range snap.NeverBackend {
		neverSet[t.Identity] = struct{}{}
	}
	for _, m := range adapted.Instructions {
		id, err := MessageIdentityOf(m)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid instruction message: %w", ErrProjectionFailed, err)
		}
		if _, ok := neverSet[id]; ok {
			return nil, fmt.Errorf("%w: adapted instructions still contains never_backend %s", ErrProjectionFailed, id)
		}
	}
	if adapted.HasItemAuthority() {
		originals, err := originalMessageIdentities(adapted.Items)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrProjectionFailed, err)
		}
		for i := range adapted.Items {
			if id, ok := originals[i]; ok {
				if _, excluded := neverSet[id]; excluded {
					return nil, fmt.Errorf("%w: adapted still contains never_backend %s", ErrProjectionFailed, id)
				}
			}
		}
		for _, it := range adapted.Items {
			if it.MessageEnvelope != nil || it.Kind != aipapi.ItemKindMessage {
				continue
			}
			id, err := ItemIdentityOf(it)
			if err != nil {
				continue
			}
			if _, ok := neverSet[id]; ok {
				return nil, fmt.Errorf("%w: adapted still contains never_backend %s", ErrProjectionFailed, id)
			}
		}
	} else {
		for _, m := range adapted.Messages {
			if id, err := MessageIdentityOf(m); err == nil {
				if _, ok := neverSet[id]; ok {
					return nil, fmt.Errorf("%w: adapted messages still contains never_backend %s", ErrProjectionFailed, id)
				}
			}
		}
	}
	return AdaptedInjectedPositions(reasserted, adapted, provenance)
}
