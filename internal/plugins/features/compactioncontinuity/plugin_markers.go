package compactioncontinuity

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/injection"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/observability"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

const maxCorrelatedTurns = 1024

var errTurnAuthority = errors.New("compaction-continuity: turn authority unavailable")

type turnKey struct {
	turnID  string
	traceID string
	aLegID  string
}

func turnIdentity(ctx context.Context, meta compaction.PreservationMeta) turnKey {
	view, _ := session.SessionViewFromContext(ctx)
	return turnKey{turnID: view.TurnID, traceID: strings.TrimSpace(meta.TraceID), aLegID: strings.TrimSpace(meta.ALegID)}
}

func (k turnKey) valid() bool { return k.traceID != "" && k.aLegID != "" }

// The stock canonical before-request callback runs once even when its preview
// is not a candidate. Open and response producers can then distinguish an
// observed, unclaimed turn from a continuation whose proof is unavailable.
func (p *Plugin) observeTurn(ctx context.Context, meta compaction.PreservationMeta) {
	key := turnIdentity(ctx, meta)
	if !key.valid() {
		return
	}
	p.markerMu.Lock()
	var displaced bool
	if p.turns[key] == nil {
		_, displaced = p.addTurnLocked(key, time.Now())
	}
	p.markerMu.Unlock()
	if displaced {
		p.observeFailure(observability.StageCallback, observability.OutcomeSaturated, meta.TraceID, "")
	}
}

func (p *Plugin) addTurnLocked(key turnKey, now time.Time) (*turnRecord, bool) {
	if p.turns == nil {
		p.turns = make(map[turnKey]*turnRecord)
	}
	var displaced bool
	if len(p.turns) >= maxCorrelatedTurns {
		oldest, ok := p.turnOrder.Front().Value.(*turnRecord)
		if !ok {
			return nil, false
		}
		displaced = !oldest.closed && oldest.expiresAt.After(now)
		p.removeTurnLocked(oldest)
	}
	turn := &turnRecord{key: key, expiresAt: now.Add(2 * time.Hour)}
	turn.order = p.turnOrder.PushBack(turn)
	p.turns[key] = turn
	return turn, displaced
}

func (p *Plugin) removeTurnLocked(turn *turnRecord) {
	delete(p.turns, turn.key)
	p.turnOrder.Remove(turn.order)
}

func (p *Plugin) captureTurn(ctx context.Context, meta compaction.PreservationMeta, capture func() (ParentBranch, error)) (ParentBranch, *turnRecord, error) {
	key := turnIdentity(ctx, meta)
	if !key.valid() {
		return ParentBranch{}, nil, errTurnAuthority
	}
	p.markerMu.Lock()
	now := time.Now()
	turn := p.turns[key]
	// Standalone callbacks without a stock opened attempt may start a turn.
	// For a stock attempt, an absent record never licenses a fresh capture.
	if turn == nil && key.turnID == "" && meta.AttemptSeq == 0 {
		turn, _ = p.addTurnLocked(key, now)
	}
	if turn == nil || turn.closed || !turn.expiresAt.After(now) {
		p.markerMu.Unlock()
		return ParentBranch{}, nil, errTurnAuthority
	}
	if turn.parent.Binding != "" {
		parent := turn.parent
		p.markerMu.Unlock()
		return parent, turn, nil
	}
	if turn.claimed {
		p.markerMu.Unlock()
		return ParentBranch{}, nil, errTurnAuthority
	}
	turn.claimed = true
	p.markerMu.Unlock()

	parent, err := capture()
	if err != nil {
		return ParentBranch{}, nil, err
	}
	if !validParentBranch(parent) {
		return ParentBranch{}, nil, errTurnAuthority
	}
	p.markerMu.Lock()
	defer p.markerMu.Unlock()
	if !p.turnCurrentLocked(turn) {
		return ParentBranch{}, nil, errTurnAuthority
	}
	turn.parent = parent
	return parent, turn, nil
}

func (p *Plugin) turnCurrentLocked(turn *turnRecord) bool {
	return turn != nil && p.turns[turn.key] == turn && !turn.closed && turn.expiresAt.After(time.Now())
}

func (p *Plugin) recordPreparedMarker(turn *turnRecord, target InjectionTarget) {
	p.markerMu.Lock()
	defer p.markerMu.Unlock()
	if p.turnCurrentLocked(turn) {
		turn.prepared = target
	}
}

func (p *Plugin) rebindPreparedMarker(turn *turnRecord, boundary string, revision uint64) {
	if strings.TrimSpace(boundary) == "" || revision == 0 {
		return
	}
	p.markerMu.Lock()
	defer p.markerMu.Unlock()
	if p.turnCurrentLocked(turn) && turn.prepared.BoundaryKey != "" {
		turn.prepared = InjectionTarget{BoundaryKey: boundary, CapsuleRevision: revision}
	}
}

func (p *Plugin) preparedMarker(turn *turnRecord, target InjectionTarget) injection.Marker {
	p.markerMu.Lock()
	defer p.markerMu.Unlock()
	if !p.turnCurrentLocked(turn) || turn.prepared != target {
		return injection.Marker{}
	}
	return injection.Marker{BranchBinding: turn.parent.Binding, BoundaryKey: target.BoundaryKey, CapsuleRevision: target.CapsuleRevision}
}

func (p *Plugin) closeTurn(ctx context.Context, meta compaction.PreservationMeta) (ParentBranch, InjectionTarget) {
	if p == nil {
		return ParentBranch{}, InjectionTarget{}
	}
	p.markerMu.Lock()
	defer p.markerMu.Unlock()
	turn := p.turns[turnIdentity(ctx, meta)]
	if turn == nil {
		return ParentBranch{}, InjectionTarget{}
	}
	active := p.turnCurrentLocked(turn)
	if turn.key.turnID != "" || meta.AttemptSeq != 0 {
		p.removeTurnLocked(turn)
	}
	if !active {
		return ParentBranch{}, InjectionTarget{}
	}
	turn.closed = true
	parent, prepared := turn.parent, turn.prepared
	turn.parent, turn.prepared = ParentBranch{}, InjectionTarget{}
	return parent, prepared
}
