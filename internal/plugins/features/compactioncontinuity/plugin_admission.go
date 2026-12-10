package compactioncontinuity

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// AdmitCompactionTurn reports whether this preserver participates in the turn
// described by the caller's context and the proxy-authoritative session view.
// Core consumes this method structurally before it runs request previews,
// detector observation, or any preserver callback.
//
// It resolves the same policy as the callbacks it gates, from the same two
// inputs: the context (trusted override) and the borrowed view (labels). The
// gate therefore cannot admit a turn that a later callback declines. The view
// is read in place, so admission clones nothing and performs no content work.
// An unbound plugin never admits work.
func (p *Plugin) AdmitCompactionTurn(ctx context.Context, view session.SessionView) bool {
	if p == nil || p.parent == nil {
		return false
	}
	return p.admitsTurn(ctx, view)
}
