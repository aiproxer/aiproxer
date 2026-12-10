package conversationprojection

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// filterByNeverSet removes reintroduced never_backend content and, for item
// authority, the item_references that target the removed concrete IDs.
func filterByNeverSet(in projectionInput, neverSet map[MessageIdentity]struct{}) (projectionInput, error) {
	if in.itemAuthority {
		items, _, err := excludeItemHistory(in.items, neverSet)
		in.items = items
		return in, err
	}
	in.legacy.instr = filterMessagesByNeverSet(in.legacy.instr, neverSet)
	in.legacy.msgs = filterMessagesByNeverSet(in.legacy.msgs, neverSet)
	return in, nil
}

// filterMessagesByNeverSet drops excluded messages, keeping unidentifiable
// messages exactly as the identity-scanning version did.
func filterMessagesByNeverSet(in identityTrajectory[aipapi.Message], neverSet map[MessageIdentity]struct{}) identityTrajectory[aipapi.Message] {
	kept := make([]bool, in.len())
	for i := range in.elems {
		kept[i] = true
		id, err := in.identity(i)
		if err != nil {
			continue
		}
		if _, ok := neverSet[id]; ok {
			kept[i] = false
		}
	}
	return in.retained(kept)
}

// filteredFromIdentities derives Reassert's never_backend-filtered baseline from
// the cleaned trajectory's identity table. The identities of the cleaned call
// are exactly those of the fallback Project input, so rebuilding them through
// FilterNeverBackend and identifyCall would hash the same trajectory twice more.
func filteredFromIdentities(in projectionInput, tags []Tag) (projectionInput, error) {
	if in.itemAuthority {
		filtered, _, err := excludeItems(in.items, tags)
		if err != nil {
			return projectionInput{}, err
		}
		return projectionInput{itemAuthority: true, items: filtered}, nil
	}
	filtered, _, err := excludeLegacy(in.legacy, tags)
	if err != nil {
		return projectionInput{}, err
	}
	return projectionInput{legacy: filtered}, nil
}
