package conversationprojection

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

type directiveStateKey struct{}

// DirectiveSnapshot freezes request-owned occurrence facts for isolated candidates.
type (
	DirectiveSnapshot struct{ state *directiveLedger }
	directiveLedger   struct {
		owner     *byte
		entries   []aipapi.AuthorityOccurrence
		facts     policydecision.DirectiveOwnership
		projected map[policydecision.DirectivePosition]bool
		next      uint64
		version   uint64
	}
)

func (s *DirectiveState) Snapshot() DirectiveSnapshot {
	if s == nil {
		return DirectiveSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ledger := s.clone()
	return DirectiveSnapshot{state: &ledger}
}

func DirectiveStateFromSnapshot(snapshot DirectiveSnapshot) *DirectiveState {
	if snapshot.state == nil {
		return nil
	}
	return &DirectiveState{directiveLedger: snapshot.state.clone()}
}

func (s *DirectiveState) BelongsTo(snapshot DirectiveSnapshot) bool {
	return s != nil && snapshot.state != nil && s.owner == snapshot.state.owner
}

// DirectiveState is the request owner's content-free occurrence ledger. Fork it
// before candidate work; mutation receipts never publish policy outcomes.
type DirectiveState struct {
	mu sync.Mutex
	directiveLedger
}

func NewDirectiveState(call aipapi.Call, sourceComplete bool) *DirectiveState {
	entries := aipapi.AuthorityOccurrences(call)
	if entries == nil {
		return nil
	}
	return &DirectiveState{directiveLedger: directiveLedger{owner: new(byte), entries: entries, facts: policydecision.DirectiveOwnership{Complete: true, SourceMappingComplete: sourceComplete}}}
}

func WithDirectiveState(ctx context.Context, s *DirectiveState) context.Context {
	return context.WithValue(ctx, directiveStateKey{}, s)
}

func DirectiveStateFromContext(ctx context.Context) *DirectiveState {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(directiveStateKey{}).(*DirectiveState)
	return s
}

func (l directiveLedger) clone() directiveLedger {
	l.entries = slices.Clone(l.entries)
	l.facts.Owned = slices.Clone(l.facts.Owned)
	l.projected = maps.Clone(l.projected)
	return l
}

func (s *DirectiveState) Facts(call aipapi.Call) policydecision.DirectiveOwnership {
	if s == nil {
		return policydecision.DirectiveOwnership{}
	}
	entries := aipapi.AuthorityOccurrences(call)
	s.mu.Lock()
	defer s.mu.Unlock()
	if entries == nil || !slices.Equal(s.entries, entries) {
		return policydecision.DirectiveOwnership{}
	}
	out := s.facts
	out.Owned = slices.Clone(out.Owned)
	return out
}

func (s *DirectiveState) Invalidate(call aipapi.Call) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = aipapi.AuthorityOccurrences(call)
	s.facts = policydecision.DirectiveOwnership{}
	s.projected = nil
	s.version++
}

type DirectiveCapture struct {
	mu                        sync.Mutex
	state                     *DirectiveState
	turn                      *policydecision.Turn
	before                    []aipapi.AuthorityOccurrence
	version                   uint64
	closed, reported, invalid bool
	report                    policydecision.DirectiveMutation
}

func BeginDirectiveMutation(ctx context.Context, call aipapi.Call) (context.Context, *DirectiveCapture) {
	s := DirectiveStateFromContext(ctx)
	if s == nil {
		return ctx, nil
	}
	capture := &DirectiveCapture{state: s, turn: policydecision.TurnFromContext(ctx), before: aipapi.AuthorityOccurrences(call)}
	s.mu.Lock()
	capture.version = s.version
	s.mu.Unlock()
	return policydecision.WithDirectiveReporter(ctx, func(report policydecision.DirectiveMutation) bool {
		capture.mu.Lock()
		defer capture.mu.Unlock()
		if capture.closed {
			return false
		}
		if capture.reported {
			capture.invalid = true
			return false
		}
		capture.reported = true
		capture.report = report
		return true
	}), capture
}

// Discard closes a transactional invocation whose call was rolled back exactly.
func (c *DirectiveCapture) Discard() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

// Commit consumes only the accepted invocation's receipt. Unknown mutations,
// including equal-looking replacement occurrences, invalidate both coverages.
func (c *DirectiveCapture) Commit(ctx context.Context, call aipapi.Call) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	report, reported, invalid := c.report, c.reported, c.invalid
	c.mu.Unlock()
	s := c.state
	if s == nil {
		return
	}
	after := aipapi.AuthorityOccurrences(call)
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := after != nil && ctx != nil && ctx.Err() == nil && c.turn != nil && policydecision.TurnFromContext(ctx) == c.turn && reported && !invalid && s.version == c.version && slices.Equal(s.entries, c.before)
	sourceComplete := valid && s.facts.SourceMappingComplete && report.PreservesSourceMapping
	facts := s.facts
	facts.Owned = slices.Clone(facts.Owned)
	if valid && report.PreservesExisting {
		moves := make(map[policydecision.DirectivePosition]policydecision.DirectivePosition, len(report.Moved))
		for _, move := range report.Moved {
			if _, exists := moves[move.From]; exists {
				valid = false
			}
			moves[move.From] = move.To
		}
		for i := range facts.Owned {
			if dest, ok := moves[facts.Owned[i].Position]; ok {
				facts.Owned[i].Position = dest
			}
		}
		for _, pos := range report.Emitted {
			s.next++
			facts.Owned = append(facts.Owned, policydecision.OwnedDirective{Position: pos, ID: s.next})
		}
		used := make(map[policydecision.DirectivePosition]bool, len(facts.Owned))
		privileged := privilegedPositions(after)
		for _, owned := range facts.Owned {
			if !privileged[owned.Position] || used[owned.Position] {
				valid = false
			}
			used[owned.Position] = true
		}
	} else {
		valid = false
	}
	if !valid {
		facts = policydecision.DirectiveOwnership{}
	}
	facts.SourceMappingComplete = sourceComplete
	s.entries, s.facts = after, facts
	s.version++
	// A later projection may reuse only positions the trusted mutation left fixed.
	if len(report.Moved) > 0 || !valid {
		s.projected = nil
	}
}

func privilegedPositions(entries []aipapi.AuthorityOccurrence) map[policydecision.DirectivePosition]bool {
	out := make(map[policydecision.DirectivePosition]bool)
	for _, entry := range entries {
		if entry.IsInstruction() {
			out[entry.Position] = true
		}
	}
	return out
}
