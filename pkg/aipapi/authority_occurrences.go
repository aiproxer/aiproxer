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

// AuthorityOccurrences returns the ordered, bounded structure of the call's
// active authority without normalizing or materializing content.
func AuthorityOccurrences(call Call) []AuthorityOccurrence {
	if validateItemCount(call.Items) != nil || validateMessageEnvelopes(call.Items) != nil || len(call.Instructions) > MaxItems || len(call.Messages) > MaxItems {
		return nil
	}
	out := make([]AuthorityOccurrence, 0, len(call.Instructions)+len(call.Messages)+len(call.Items))
	for i, msg := range call.Instructions {
		out = append(out, AuthorityOccurrence{AuthorityPosition{AuthorityInstructions, i}, msg.Role, ItemKindMessage})
	}
	if call.HasItemAuthority() {
		for i, item := range call.Items {
			out = append(out, AuthorityOccurrence{AuthorityPosition{AuthorityItems, i}, item.Role, item.Kind})
		}
		return out
	}
	for i, msg := range call.Messages {
		out = append(out, AuthorityOccurrence{AuthorityPosition{AuthorityMessages, i}, msg.Role, ItemKindMessage})
	}
	return out
}
