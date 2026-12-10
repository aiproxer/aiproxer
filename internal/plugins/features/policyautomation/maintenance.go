package policyautomation

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const (
	MaxWindows          = 32
	MaxWindowTargets    = 64
	MaxAutomaticTargets = 256
)

var (
	ErrInvalidWindow  = errors.New("invalid maintenance window")
	ErrWindowCapacity = errors.New("automatic window capacity reached")
)

type window struct{ state WindowState }

func cloneWindow(in WindowDefinition) WindowDefinition {
	in.Identities = slices.Clone(in.Identities)
	in.Sessions = slices.Clone(in.Sessions)
	in.Backends = slices.Clone(in.Backends)
	return in
}

func validWindow(id string, in WindowDefinition) bool {
	_, startOffset := in.Start.Zone()
	_, endOffset := in.End.Zone()
	count := len(in.Identities) + len(in.Sessions) + len(in.Backends)
	if !scope.IsSafeScopeID(id) || in.Start.IsZero() || in.End.IsZero() || startOffset != 0 || endOffset != 0 ||
		in.Start.Year() < 1 || in.End.Year() > 9999 || !in.Start.Before(in.End) || in.End.Sub(in.Start) > 720*time.Hour || count < 1 || count > MaxWindowTargets {
		return false
	}
	for _, key := range in.Identities {
		if !key.Qualifier.Valid() || key.ID == "" {
			return false
		}
		switch key.Kind {
		case "principal", "credential", "tenant", "department":
		default:
			return false
		}
	}
	for _, key := range in.Sessions {
		if !key.Qualifier.Valid() || key.ID == "" {
			return false
		}
	}
	for _, id := range in.Backends {
		if id == "" {
			return false
		}
	}
	return true
}

func sameWindow(a, b WindowDefinition) bool {
	return a.Start.Equal(b.Start) && a.End.Equal(b.End) && slices.Equal(a.Identities, b.Identities) && slices.Equal(a.Sessions, b.Sessions) && slices.Equal(a.Backends, b.Backends)
}

func windowCurrent(in WindowDefinition, now time.Time) bool {
	return !now.Before(in.Start) && now.Before(in.End)
}

func windowStatus(in WindowDefinition, now time.Time) string {
	if now.Before(in.Start) {
		return "scheduled"
	}
	if !now.Before(in.End) {
		return "expired"
	}
	return "active"
}

func windowTargets(in WindowDefinition) Contributions {
	var out Contributions
	for _, key := range in.Identities {
		out.Identities = append(out.Identities, IdentityContribution{IdentityTarget: key, ExpiresAt: in.End})
	}
	for _, key := range in.Sessions {
		out.Sessions = append(out.Sessions, SessionContribution{SessionTarget: key, ExpiresAt: in.End})
	}
	for _, id := range in.Backends {
		out.Backends = append(out.Backends, BackendContribution{ID: id, ExpiresAt: in.End})
	}
	return out
}

func (s *Service) PutWindow(ctx context.Context, id string, in WindowDefinition, actor management.Grant) (state WindowState, err error) {
	defer s.finishOperation(&err)
	if err := ctx.Err(); err != nil {
		return WindowState{}, err
	}
	if !validActor(actor) {
		return WindowState{}, management.ErrForbidden
	}
	if !validWindow(id, in) {
		return WindowState{}, ErrInvalidWindow
	}
	in = cloneWindow(in)
	in.Start, in.End = in.Start.UTC().Round(0), in.End.UTC().Round(0)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return WindowState{}, ErrClosed
	}
	prior := s.windows[id]
	if prior != nil && sameWindow(prior.state.Definition, in) {
		return windowState(prior, s.now()), nil
	}
	if prior == nil && len(s.windows) >= MaxWindows {
		return WindowState{}, ErrWindowCapacity
	}
	if !s.windowCapacityLocked(id, in) {
		return WindowState{}, ErrWindowCapacity
	}
	if s.validateTargets == nil || s.validateTargets(windowTargets(in)) != nil {
		return WindowState{}, ErrPublish
	}
	next := &window{state: WindowState{ID: id, Definition: in, Actor: actor.Actor}}
	if err := s.publishReplacementLocked("", nil, id, next); err != nil {
		return WindowState{}, err
	}
	s.windows[id] = next
	event := "accepted"
	if prior != nil {
		event = "updated"
	}
	s.auditWindow(next, event)
	s.startLocked()
	return windowState(next, s.now()), nil
}

func (s *Service) DeleteWindow(ctx context.Context, id string, actor management.Grant) (removed bool, err error) {
	defer s.finishOperation(&err)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !validActor(actor) {
		return false, management.ErrForbidden
	}
	if !scope.IsSafeScopeID(id) {
		return false, ErrInvalidWindow
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	if s.windows[id] == nil {
		return false, nil
	}
	if err := s.publishReplacementLocked("", nil, id, nil); err != nil {
		return false, err
	}
	delete(s.windows, id)
	s.auditWindow(&window{state: WindowState{ID: id, Actor: actor.Actor}}, "removed")
	return true, nil
}

// Capacity includes all definitions, including future and expired full keys.
func (s *Service) windowCapacityLocked(id string, replacement WindowDefinition) bool {
	identities := make(map[IdentityTarget]struct{})
	sessions := make(map[SessionTarget]struct{})
	backends := make(map[string]struct{})
	add := func(in WindowDefinition) {
		for _, key := range in.Identities {
			identities[key] = struct{}{}
		}
		for _, key := range in.Sessions {
			sessions[key] = struct{}{}
		}
		for _, key := range in.Backends {
			backends[key] = struct{}{}
		}
	}
	for key, w := range s.windows {
		if key != id {
			add(w.state.Definition)
		}
	}
	add(replacement)
	return len(identities) <= MaxAutomaticTargets && len(sessions) <= MaxAutomaticTargets && len(backends) <= MaxAutomaticTargets
}

func (s *Service) appendWindowsLocked(out *Contributions, id string, replacement *window, now time.Time) {
	identities := make(map[IdentityTarget]time.Time)
	sessions := make(map[SessionTarget]time.Time)
	backends := make(map[string]time.Time)
	add := func(w *window) {
		if w == nil || !windowCurrent(w.state.Definition, now) {
			return
		}
		in := w.state.Definition
		for _, key := range in.Identities {
			if identities[key].Before(in.End) {
				identities[key] = in.End
			}
		}
		for _, key := range in.Sessions {
			if sessions[key].Before(in.End) {
				sessions[key] = in.End
			}
		}
		for _, key := range in.Backends {
			if backends[key].Before(in.End) {
				backends[key] = in.End
			}
		}
	}
	for key, w := range s.windows {
		if key != id {
			add(w)
		}
	}
	add(replacement)
	for key, end := range identities {
		out.Identities = append(out.Identities, IdentityContribution{IdentityTarget: key, ExpiresAt: end})
	}
	for key, end := range sessions {
		out.Sessions = append(out.Sessions, SessionContribution{SessionTarget: key, ExpiresAt: end})
	}
	for key, end := range backends {
		out.Backends = append(out.Backends, BackendContribution{ID: key, ExpiresAt: end})
	}
}

func (s *Service) appliedWindowsLocked(id string, replacement *window, now time.Time) {
	apply := func(w *window) {
		if w == nil {
			return
		}
		status := windowStatus(w.state.Definition, now)
		active := windowCurrent(w.state.Definition, now)
		changed := w.state.Status != status || w.state.Outcome != ""
		w.state.Status, w.state.Applied, w.state.Outcome = status, active, ""
		if changed {
			s.auditWindow(w, status)
		}
	}
	for key, w := range s.windows {
		if key != id {
			apply(w)
		}
	}
	apply(replacement)
}

func (s *Service) evaluateWindowsLocked(now time.Time, changed bool) {
	for _, w := range s.windows {
		if windowStatus(w.state.Definition, now) != w.state.Status || w.state.Outcome != "" {
			changed = true
		}
	}
	if !changed {
		return
	}
	if err := s.publishReplacementLocked("", nil, "", nil); err != nil && !s.failed {
		for _, w := range s.windows {
			if w.state.Status != "degraded" {
				w.state.Status, w.state.Outcome = "degraded", "preparation"
				s.auditWindow(w, "degraded")
			}
		}
	}
}

func windowState(w *window, now time.Time) WindowState {
	out := w.state
	if !now.Before(out.Definition.End) && out.Outcome == "" {
		// Admission owners stop at the absolute end deadline; a snapshot taken
		// before the next periodic reevaluation reports the same expiry rather
		// than a stale active label or a false backend-unavailable degradation.
		out.Status, out.Applied = "expired", false
	}
	out.Definition = cloneWindow(out.Definition)
	return out
}

func (s *Service) windowsLocked() []WindowState {
	out := make([]WindowState, 0, len(s.windows))
	now := s.now()
	for _, w := range s.windows {
		out = append(out, windowState(w, now))
	}
	slices.SortFunc(out, func(a, b WindowState) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (s *Service) auditWindow(w *window, event string) {
	guarded(func() {
		s.logger.Info("policy_automation", "event", event, "window", w.state.ID, "actor", w.state.Actor, "outcome", w.state.Outcome, "applied", w.state.Applied)
	})
}
