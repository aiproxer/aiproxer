package policydecision

import (
	"context"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// DirectiveRegion identifies a coordinate in the evaluated canonical authority.
type DirectiveRegion = aipapi.AuthorityRegion

const (
	DirectiveRegionUnknown      = aipapi.AuthorityUnknown
	DirectiveRegionItems        = aipapi.AuthorityItems
	DirectiveRegionInstructions = aipapi.AuthorityInstructions
	DirectiveRegionMessages     = aipapi.AuthorityMessages
)

// DirectivePosition identifies one occurrence, not a matching text or item ID.
type DirectivePosition = aipapi.AuthorityPosition

// OwnedDirective identifies a trusted producer's exact turn-local emission.
type OwnedDirective struct {
	Position DirectivePosition
	ID       uint64
}

// DirectiveOwnership is content-free evidence for the exact evaluated snapshot.
// Complete distinguishes authoritative empty evidence from unavailable coverage.
// Only trusted invocation owners may attach it, after validating positions and
// roles against the actual call. Never copy it across a mutation or a new turn.
type DirectiveOwnership struct {
	Complete bool
	// SourceMappingComplete independently certifies visible source-role and
	// placement fidelity. Ownership completeness does not imply this coverage.
	SourceMappingComplete bool
	Owned                 []OwnedDirective
}

// WithDirectiveOwnership detaches and binds evidence to the current policy turn.
// Missing turn authority or malformed evidence produces unavailable coverage.
func WithDirectiveOwnership(ctx context.Context, facts DirectiveOwnership) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	turn := TurnFromContext(ctx)
	if turn == nil {
		facts = DirectiveOwnership{}
	} else if !validDirectiveOwnership(facts) {
		facts.Complete = false
		facts.Owned = nil
	}
	facts.Owned = slices.Clone(facts.Owned)
	return context.WithValue(ctx, directiveOwnershipKey{}, directiveOwnershipBinding{turn: turn, facts: facts})
}

// DirectiveOwnershipFromContext returns detached evidence for this invocation.
// Missing or differently bound turn authority returns unavailable coverage.
func DirectiveOwnershipFromContext(ctx context.Context) DirectiveOwnership {
	if ctx == nil {
		return DirectiveOwnership{}
	}
	binding, ok := ctx.Value(directiveOwnershipKey{}).(directiveOwnershipBinding)
	if !ok || binding.turn == nil || binding.turn != TurnFromContext(ctx) {
		return DirectiveOwnership{}
	}
	facts := binding.facts
	facts.Owned = slices.Clone(facts.Owned)
	return facts
}

// DirectiveEvidenceConsumer opts an existing policy participant into core
// directive evidence construction; absent participants keep the no-policy path.
type DirectiveEvidenceConsumer interface{ NeedsDirectiveEvidence() bool }

type (
	directiveOwnershipKey     struct{}
	directiveOwnershipBinding struct {
		turn  *Turn
		facts DirectiveOwnership
	}
)

func validDirectiveOwnership(facts DirectiveOwnership) bool {
	if !facts.Complete || len(facts.Owned) > aipapi.MaxItems {
		return false
	}
	positions := make(map[DirectivePosition]bool, len(facts.Owned))
	identities := make(map[uint64]bool, len(facts.Owned))
	for _, owned := range facts.Owned {
		pos := owned.Position
		if owned.ID == 0 || pos.Region < DirectiveRegionItems || pos.Region > DirectiveRegionMessages || pos.Index < 0 || pos.Index >= aipapi.MaxItems || positions[pos] || identities[owned.ID] {
			return false
		}
		positions[pos], identities[owned.ID] = true, true
	}
	return true
}
