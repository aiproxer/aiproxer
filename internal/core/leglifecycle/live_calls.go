package leglifecycle

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type LiveFacts struct {
	StartedAt       time.Time
	Frontend        string
	Agent           string
	ClientIP        string
	Principal       string
	Credential      string
	Tenant          string
	Department      string
	TenantKnown     bool
	DepartmentKnown bool
}

func (f LiveFacts) principalScope() scope.PrincipalScopeView {
	return scope.PrincipalScopeView{
		TenantID:     scope.Value{Known: f.TenantKnown, Value: f.Tenant},
		DepartmentID: scope.Value{Known: f.DepartmentKnown, Value: f.Department},
	}
}

type LiveCandidate struct {
	Backend string
	Model   string
}

type LiveBLeg struct {
	ID      string
	Backend string
	Model   string
	State   string
}

type LiveCall struct {
	LiveFacts
	ALegID string
	BLegs  []LiveBLeg
}

// LiveObservation owns inventory metadata for one execution, independently of
// the cancellation scope (which ordinary executions of the same A-leg share).
// Each observation is also independently withdrawable by attribution-based actions.
type LiveObservation struct {
	coordinator     *Coordinator
	scope           *ALeg
	id              string
	facts           LiveFacts
	operatorContext context.Context
	operatorCancel  context.CancelFunc
	sequence        uint64
	candidates      []LiveBLeg // protected by scope.mu; detached values only
	candidateBytes  int
	candidateCut    bool
	candidateRedact bool
}

type liveAttemptFacts struct {
	owner  *LiveObservation
	target LiveCandidate
}

// ObserveLocalCall registers a scope-less local served stream. Nil means an
// operator session block refused it before registration.
func (c *Coordinator) ObserveLocalCall(id string, facts LiveFacts) *LiveObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionBlockedForLocked(id, facts.principalScope(), c.sessionClock()) {
		return nil
	}
	return c.observeLiveCallLocked(id, nil, facts)
}

func (c *Coordinator) observeLiveCallLocked(id string, scope *ALeg, facts LiveFacts) *LiveObservation {
	c.observationSequence++
	o := &LiveObservation{coordinator: c, scope: scope, id: id, facts: facts, sequence: c.observationSequence}
	o.operatorContext, o.operatorCancel = context.WithCancel(context.Background())
	if c.live == nil {
		c.live = make(map[*LiveObservation]struct{})
	}
	c.live[o] = struct{}{}
	return o
}

func (o *LiveObservation) End() bool {
	if o == nil {
		return false
	}
	c := o.coordinator
	now := c.sessionClock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, active := c.live[o]; !active {
		return false
	}
	c.retainEndedLocked(o, now)
	delete(c.live, o)
	if o.scope != nil && !o.scope.turnScoped {
		for sibling := range c.live {
			if sibling.scope != nil && sibling.scope.aLegLifecycle == o.scope.aLegLifecycle {
				return true
			}
		}
		if c.alegs[o.id] == o.scope {
			delete(c.alegs, o.id)
		}
	}
	return true
}

func (c *Coordinator) Snapshot() []LiveCall {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out, _ := c.snapshotLocked()
	return out
}

// snapshotLocked returns live rows with the observation that owns each row.
// The caller holds c.mu.
func (c *Coordinator) snapshotLocked() ([]LiveCall, []*LiveObservation) {
	if len(c.live) == 0 {
		return nil, nil
	}
	out := make([]LiveCall, 0, len(c.live))
	owners := make([]*LiveObservation, 0, len(c.live))
	byScope := make(map[*aLegLifecycle][]int, len(c.live))
	for o := range c.live {
		owners = append(owners, o)
		out = append(out, LiveCall{ALegID: o.id, LiveFacts: o.facts})
		if o.scope != nil {
			a := o.scope.aLegLifecycle
			byScope[a] = append(byScope[a], len(out)-1)
		}
	}
	for a, rows := range byScope {
		a.mu.Lock()
		for _, i := range rows {
			out[i].BLegs = liveBLegsLocked(owners[i], a)
		}
		a.mu.Unlock()
	}
	return out, owners
}

// liveBLegsLocked projects the B-legs this observation owns, which is also the
// exact unit an attribution withdrawal may cancel. The caller holds a.mu.
func liveBLegsLocked(o *LiveObservation, a *aLegLifecycle) []LiveBLeg {
	if a == nil || o == nil {
		return nil
	}
	var legs []LiveBLeg
	for id, launch := range a.launches {
		if launch.facts.owner == o {
			legs = append(legs, LiveBLeg{ID: id, Backend: launch.facts.target.Backend, Model: launch.facts.target.Model, State: "launching"})
		}
	}
	for id, leg := range a.blegs {
		if _, launching := a.launches[id]; launching || leg.facts.owner != o {
			continue
		}
		state := "opened"
		if leg.bridged {
			state = "bridged"
		}
		legs = append(legs, LiveBLeg{ID: id, Backend: leg.facts.target.Backend, Model: leg.facts.target.Model, State: state})
	}
	return legs
}

func (a *ALeg) MarkBridged(id string, previous ...string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.markBridgedLocked(id, previous)
}

func (a *aLegLifecycle) markBridgedLocked(id string, previous []string) {
	if _, launching := a.launches[id]; launching {
		return
	}
	if leg, ok := a.blegs[id]; ok && !leg.bridged && leg.facts.owner != nil {
		for _, prior := range previous {
			if old, ok := a.blegs[prior]; ok && old.bridged {
				old.bridged = false
				a.blegs[prior] = old
				old.facts.owner.rememberCandidateLocked(prior, old.facts.target, "opened")
			}
		}
		leg.bridged = true
		a.blegs[id] = leg
		leg.facts.owner.rememberCandidateLocked(id, leg.facts.target, "bridged")
	}
}
