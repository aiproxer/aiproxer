package conversationprojection

import (
	"context"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

// ApplyDirectiveAdaptation consumes the accepted conversion owner's occurrence
// correspondence and the existing projection verifier's adapted positions.
func ApplyDirectiveAdaptation(ctx context.Context, before, after aipapi.Call, destinations []aipapi.AuthorityPosition, verified []InjectedPosition) {
	s := DirectiveStateFromContext(ctx)
	if s == nil {
		return
	}
	previous, current := aipapi.AuthorityOccurrences(before), aipapi.AuthorityOccurrences(after)
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := previous != nil && current != nil && destinations != nil && slices.Equal(s.entries, previous) && len(previous) == len(destinations) && len(current) == len(destinations)
	mapping := make(map[policydecision.DirectivePosition]policydecision.DirectivePosition, len(destinations))
	if valid {
		for i, old := range previous {
			if current[i].Position != destinations[i] {
				valid = false
				break
			}
			mapping[old.Position] = destinations[i]
		}
	}
	projected := make(map[policydecision.DirectivePosition]bool, len(s.projected))
	if valid {
		for pos := range s.projected {
			dest, ok := mapping[pos]
			if !ok {
				valid = false
				break
			}
			projected[dest] = true
		}
	}
	if valid && len(verified) > 0 {
		valid = len(verified) == len(projected)
		for _, position := range verified {
			i := position.TrajectoryIndex
			if i < 0 || i >= len(current) || !projected[current[i].Position] {
				valid = false
				break
			}
		}
	}
	if valid {
		for i := range s.facts.Owned {
			dest, ok := mapping[s.facts.Owned[i].Position]
			if !ok {
				valid = false
				break
			}
			s.facts.Owned[i].Position = dest
		}
	}
	if !valid {
		s.facts = policydecision.DirectiveOwnership{}
		projected = nil
	}
	s.entries, s.projected = current, projected
	s.version++
}

// ApplyDirectiveProjection records the actual projection owner's ordered copies
// and emissions. Filtering or unknown lineage is unavailable, not reconstructed
// from matching text. Reassertion replaces only previously proven overlay copies.
func ApplyDirectiveProjection(ctx context.Context, before, after aipapi.Call, evidence *ProjectionEvidence, reassert bool) {
	s := DirectiveStateFromContext(ctx)
	if s == nil {
		return
	}
	previous, current := aipapi.AuthorityOccurrences(before), aipapi.AuthorityOccurrences(after)
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := slices.Equal(s.entries, previous) && evidence != nil && evidence.FilteredCount == 0 && before.HasItemAuthority() == after.HasItemAuthority()
	emitted := make(map[policydecision.DirectivePosition]bool)
	positions := make(map[policydecision.DirectivePosition]bool, len(current))
	for _, entry := range current {
		positions[entry.Position] = true
	}
	if evidence != nil {
		for _, p := range evidence.Provenance {
			var pos policydecision.DirectivePosition
			switch p.InjectedAuthority {
			case "item":
				pos = policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: p.InjectedItemIndex}
			case "legacy":
				if p.InjectedLegacyIndex == nil || p.InjectedLegacyIsInstruction == nil {
					valid = false
					continue
				}
				region := policydecision.DirectiveRegionMessages
				if *p.InjectedLegacyIsInstruction {
					region = policydecision.DirectiveRegionInstructions
				}
				pos = policydecision.DirectivePosition{Region: region, Index: *p.InjectedLegacyIndex}
			default:
				valid = false
				continue
			}
			if emitted[pos] || !positions[pos] {
				valid = false
			}
			emitted[pos] = true
		}
	}
	oldBase, newBase := make([]aipapi.AuthorityOccurrence, 0, len(previous)), make([]aipapi.AuthorityOccurrence, 0, len(current))
	for _, entry := range previous {
		if !reassert || !s.projected[entry.Position] {
			oldBase = append(oldBase, entry)
		}
	}
	for _, entry := range current {
		if !emitted[entry.Position] {
			newBase = append(newBase, entry)
		}
	}
	mapping := make(map[policydecision.DirectivePosition]policydecision.DirectivePosition, len(oldBase))
	if len(oldBase) != len(newBase) {
		valid = false
	} else {
		for i, old := range oldBase {
			next := newBase[i]
			if old.Role != next.Role || old.Kind != next.Kind {
				valid = false
			}
			mapping[old.Position] = next.Position
		}
	}
	facts := s.facts
	facts.Owned = nil
	if valid {
		for _, owned := range s.facts.Owned {
			if reassert && s.projected[owned.Position] {
				continue
			}
			dest, ok := mapping[owned.Position]
			if !ok {
				valid = false
				break
			}
			owned.Position = dest
			facts.Owned = append(facts.Owned, owned)
		}
		privileged := privilegedPositions(current)
		for _, entry := range current {
			if emitted[entry.Position] && privileged[entry.Position] {
				s.next++
				facts.Owned = append(facts.Owned, policydecision.OwnedDirective{Position: entry.Position, ID: s.next})
			}
		}
	}
	if !valid {
		facts = policydecision.DirectiveOwnership{}
	}
	s.entries, s.facts, s.projected = current, facts, emitted
	s.version++
}
