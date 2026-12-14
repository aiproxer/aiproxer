package aipapi

// AuthorityRegion identifies the authoritative coordinate space of a conversation.
type AuthorityRegion uint8

const (
	AuthorityUnknown AuthorityRegion = iota
	AuthorityItems
	AuthorityInstructions
	AuthorityMessages
)

// AuthorityPosition identifies an occurrence without inspecting its payload.
type AuthorityPosition struct {
	Region AuthorityRegion
	Index  int
}

// AuthorityOccurrence is the content-free structure of one conversation entry.
type AuthorityOccurrence struct {
	Position AuthorityPosition
	Role     Role
	Kind     ItemKind
}

// IsInstruction reports whether the occurrence carries a system or developer message.
func (o AuthorityOccurrence) IsInstruction() bool {
	return o.Kind == ItemKindMessage && (o.Role == RoleSystem || o.Role == RoleDeveloper)
}

// authorityItemsValid reports whether items pass the item-side bounds and
// original-message envelope rules AuthorityOccurrences enforces. It is the
// single authority for both, so the allocating and allocation-free paths
// cannot drift.
func authorityItemsValid(items []Item) bool {
	return validateItemCount(items) == nil && validateMessageEnvelopes(items) == nil
}

// AuthorityOccurrencesValid reports whether items satisfy exactly the
// item-side conditions under which AuthorityOccurrences(Call{Items: items})
// returns one occurrence per item, without allocating the occurrences.
// Those conditions are the item count bound and the original-message
// envelope rules; the instructions bound AuthorityOccurrences also checks
// cannot fail here because an items-only call carries no instructions.
// An empty slice is valid, matching the zero-length result for a valid call.
func AuthorityOccurrencesValid(items []Item) bool {
	return authorityItemsValid(items)
}

// AuthorityOccurrences returns the ordered, bounded structure of the call's
// active authority without normalizing or materializing content.
func AuthorityOccurrences(call Call) []AuthorityOccurrence {
	if !authorityItemsValid(call.Items) || len(call.Instructions) > MaxItems {
		return nil
	}
	out := make([]AuthorityOccurrence, 0, len(call.Instructions)+len(call.Items))
	for i, msg := range call.Instructions {
		out = append(out, AuthorityOccurrence{AuthorityPosition{AuthorityInstructions, i}, msg.Role, ItemKindMessage})
	}
	for i, item := range call.Items {
		out = append(out, AuthorityOccurrence{AuthorityPosition{AuthorityItems, i}, item.Role, item.Kind})
	}
	return out
}
