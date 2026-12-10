package leglifecycle

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
)

var ErrVisibilityClusterNotConfigured = errors.New("cluster-not-configured")

const (
	historyTTL              = 10 * time.Minute
	historyCapacity         = 1024
	candidateCapacity       = 16
	visibilityValueBytes    = 4096
	visibilitySnapshotBytes = 1 << 20
)

// VisibilityView is a detached, read-only projection, never execution authority.
type VisibilityView struct {
	Scope    string
	Coverage string
	Status   string
	AsOf     time.Time
	Sources  []VisibilitySource
}

type VisibilitySource struct {
	ID              string
	Revision        uint64
	Age             time.Duration
	Status          string
	CapturedAt      time.Time
	Truncated       bool
	ActivityUnknown bool
	Observations    []ObservationValue
}

// ExpiresAt is the original local retention deadline, not a query-relative TTL.
// A replica must transport remaining lifetime conservatively, never restart it.
type ObservationValue struct {
	ID            uint64
	Call          LiveCall
	EndedAt       time.Time
	ExpiresAt     time.Time
	State         string
	Truncated     bool
	Redacted      bool
	ScopeRedacted bool // Omitted optional scope cannot identify a trusted group.
}

// rememberCandidateLocked runs under scope.mu, never acquires coordinator.mu,
// and retains no permit or handle. Cleanup may discard the live maps afterwards.
func (o *LiveObservation) rememberCandidateLocked(id string, target LiveCandidate, state string) {
	if o == nil {
		return
	}
	b := LiveBLeg{ID: id, Backend: target.Backend, Model: target.Model, State: state}
	for _, s := range []*string{&b.ID, &b.Backend, &b.Model} {
		*s = safeVisibilityString(*s, &o.candidateRedact)
	}
	for i, old := range o.candidates {
		if old.ID == b.ID && old.Backend == b.Backend && old.Model == b.Model {
			o.candidates[i].State = state
			return
		}
	}
	size := candidateSize(b)
	if len(o.candidates) == candidateCapacity || o.candidateBytes+size > visibilityValueBytes-512 {
		o.candidateCut = true
		return
	}
	o.candidates = append(o.candidates, b)
	o.candidateBytes += size
}

func safeVisibilityString(s string, redacted *bool) string {
	if len(s) > 512 || !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		*redacted = true
		return ""
	}
	return strings.Clone(s)
}

// Six bytes per input byte bounds JSON escaping without encoding under a lock.
func candidateSize(b LiveBLeg) int {
	return 96 + 6*(len(b.ID)+len(b.Backend)+len(b.Model)+len(b.State))
}

func observationSize(v ObservationValue) int {
	f := v.Call.LiveFacts
	size := 512 + 6*(len(v.Call.ALegID)+len(f.Frontend)+len(f.Agent)+len(f.ClientIP)+len(f.Principal)+len(f.Credential)+len(f.Tenant)+len(f.Department))
	for _, b := range v.Call.BLegs {
		size += candidateSize(b)
	}
	return size
}

// observationValueLocked requires c.mu and, for scoped observations, scope.mu.
func observationValueLocked(o *LiveObservation) ObservationValue {
	v := ObservationValue{ID: o.sequence, Call: LiveCall{ALegID: o.id, LiveFacts: o.facts}, State: "unbridged"}
	if o.scope != nil {
		v.Call.BLegs = slices.Clone(o.candidates)
		v.Truncated, v.Redacted = o.candidateCut, o.candidateRedact
	}
	f := &v.Call.LiveFacts
	switch agentfacts.Family(f.Agent) {
	case agentfacts.FamilyCodex, agentfacts.FamilyRoo, agentfacts.FamilyOpenCode, agentfacts.FamilyPi, agentfacts.FamilyDroid, agentfacts.FamilyHermes:
	default:
		v.Redacted = v.Redacted || f.Agent != "" && f.Agent != "unknown"
		f.Agent = "unknown"
	}
	size := 512
	for _, s := range []*string{&v.Call.ALegID, &f.Frontend, &f.Agent, &f.ClientIP, &f.Principal, &f.Credential, &f.Tenant, &f.Department} {
		*s = safeVisibilityString(*s, &v.Redacted)
		if size+6*len(*s) > visibilityValueBytes {
			*s = ""
			v.Redacted = true
			v.Truncated = true
		}
		size += 6 * len(*s)
	}
	if f.Tenant != o.facts.Tenant {
		f.TenantKnown = false
		v.ScopeRedacted = true
	}
	if f.Department != o.facts.Department {
		f.DepartmentKnown = false
		v.ScopeRedacted = true
	}
	kept := 0
	for _, b := range v.Call.BLegs {
		if size+candidateSize(b) > visibilityValueBytes {
			v.Truncated = true
			break
		}
		size += candidateSize(b)
		kept++
	}
	v.Call.BLegs = v.Call.BLegs[:kept:kept]
	return v
}

func liveBridgeStateLocked(ctx context.Context, o *LiveObservation, a *aLegLifecycle) string {
	for _, b := range a.blegs {
		if ctx.Err() != nil {
			break
		}
		if b.facts.owner == o && b.bridged {
			return "bridged"
		}
	}
	return "unbridged"
}

func (c *Coordinator) pruneHistoryLocked(now time.Time) {
	c.recent = slices.DeleteFunc(c.recent, func(v ObservationValue) bool { return !now.Before(v.ExpiresAt) })
}

func (c *Coordinator) retainEndedLocked(o *LiveObservation, now time.Time) {
	c.pruneHistoryLocked(now)
	if o.scope != nil {
		o.scope.mu.Lock()
	}
	v := observationValueLocked(o)
	if o.scope != nil {
		o.scope.mu.Unlock()
	}
	v.EndedAt, v.ExpiresAt, v.State = now, now.Add(historyTTL), "ended"
	i, _ := slices.BinarySearchFunc(c.recent, v, func(a, b ObservationValue) int { return cmp.Or(a.EndedAt.Compare(b.EndedAt), cmp.Compare(a.ID, b.ID)) })
	c.recent = slices.Insert(c.recent, i, v)
	if len(c.recent) > historyCapacity {
		if c.recent[0].ExpiresAt.After(c.historyOmittedUntil) {
			c.historyOmittedUntil = c.recent[0].ExpiresAt
		}
		c.recent = slices.Delete(c.recent, 0, 1)
	}
}

// Visibility walks the uncapped live owner but retains only a bounded selection.
// No encoding, I/O, disposal or callbacks run while either lifecycle lock is held.
func (c *Coordinator) Visibility(ctx context.Context) (VisibilityView, error) {
	if err := ctx.Err(); err != nil {
		return VisibilityView{}, err
	}
	now := time.Now().UTC()
	if c != nil {
		now = c.sessionClock()
	}
	source := VisibilitySource{ID: "local", Status: "fresh", CapturedAt: now, Observations: []ObservationValue{}}
	if c == nil {
		return VisibilityView{Scope: "local", Coverage: "local", Status: "ok", AsOf: now, Sources: []VisibilitySource{source}}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneHistoryLocked(now)
	source.ID = c.visibilityID
	source.Truncated = now.Before(c.historyOmittedUntil)
	// Select bounded pointers lexically under c.mu before copying metadata.
	// Insertion moves pointers, not entire values, and never copies discarded facts.
	selected := make([]*LiveObservation, 0, min(len(c.live), historyCapacity)+1)
	for o := range c.live {
		if err := ctx.Err(); err != nil {
			return VisibilityView{}, err
		}
		i, _ := slices.BinarySearchFunc(selected, o, func(a, b *LiveObservation) int {
			return cmp.Or(b.facts.StartedAt.Compare(a.facts.StartedAt), cmp.Compare(b.sequence, a.sequence))
		})
		if i >= historyCapacity {
			continue
		}
		selected = slices.Insert(selected, i, o)
		if len(selected) > historyCapacity {
			selected[historyCapacity] = nil
			selected = selected[:historyCapacity]
		}
	}
	source.ActivityUnknown = len(c.live) > historyCapacity
	source.Truncated = source.Truncated || source.ActivityUnknown || len(selected)+len(c.recent) > historyCapacity
	source.Observations = make([]ObservationValue, 0, min(len(selected)+len(c.recent), historyCapacity))
	for _, o := range selected {
		if err := ctx.Err(); err != nil {
			return VisibilityView{}, err
		}
		if o.scope != nil {
			o.scope.mu.Lock()
		}
		v := observationValueLocked(o)
		if o.scope != nil {
			v.State = liveBridgeStateLocked(ctx, o, o.scope.aLegLifecycle)
			o.scope.mu.Unlock()
		}
		source.Truncated = source.Truncated || v.Truncated
		source.Observations = append(source.Observations, v)
	}
	for i := len(c.recent) - 1; i >= 0 && len(source.Observations) < historyCapacity; i-- {
		if err := ctx.Err(); err != nil {
			return VisibilityView{}, err
		}
		v := c.recent[i]
		v.Call.BLegs = slices.Clone(v.Call.BLegs)
		source.Truncated = source.Truncated || v.Truncated
		source.Observations = append(source.Observations, v)
	}
	if err := ctx.Err(); err != nil {
		return VisibilityView{}, err
	}
	size, kept := 256, 0
	for _, v := range source.Observations {
		size += observationSize(v)
		if size > visibilitySnapshotBytes {
			source.Truncated = true
			break
		}
		kept++
	}
	for _, v := range source.Observations[kept:] {
		source.ActivityUnknown = source.ActivityUnknown || v.EndedAt.IsZero()
	}
	clear(source.Observations[kept:])
	source.Observations = source.Observations[:kept:kept]
	status := "ok"
	if source.Truncated {
		status = "partial"
	}
	return VisibilityView{Scope: "local", Coverage: "local", Status: status, AsOf: now, Sources: []VisibilitySource{source}}, nil
}
