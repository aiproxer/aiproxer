package runtimebundle

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const maxBackendExclusionRules = b.MaxScopedRules

type backendAdminState struct {
	mu sync.RWMutex
	b.Snapshot
	automatic map[string]time.Time
}

func prepareAutomaticBackendExclusions(rules []routing.AutomaticBackendExclusion) (routing.PreparedBackendExclusions, error) {
	for _, rule := range rules {
		if coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(rule.Backend)}) != nil {
			return routing.PreparedBackendExclusions{}, routing.ErrInvalidAutomaticBackend
		}
	}
	return routing.PrepareAutomaticBackendExclusions(rules)
}

// installAutomatic changes only process-local declarative intent, never a manual
// snapshot, inventory fence, breaker or accepted bridge.
func (s *backendAdminState) installAutomatic(prepared routing.PreparedBackendExclusions) {
	next := prepared.Deadlines()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.automatic = next
}

// activeAutomaticLocked never prunes declarative IDs against a candidate inventory.
// Caller holds s.mu; empty automation does not sample the clock.
func (s *backendAdminState) activeAutomaticLocked() map[string]time.Time {
	if len(s.automatic) == 0 {
		return nil
	}
	now := time.Now()
	active := make(map[string]time.Time, len(s.automatic))
	for id, deadline := range s.automatic {
		if now.Before(deadline) {
			active[id] = deadline
		}
	}
	return active
}

// BackendPolicyExclusions reports active declarative targets separately from the
// manual backend list. Presence comes only from the accepted generation inventory.
func (h *Host) BackendPolicyExclusions(ctx context.Context) ([]management.BackendPolicyExclusion, error) {
	if h.process.backendRuntime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, backendOperationTimeout)
		defer cancel()
	}
	rows := []management.BackendPolicyExclusion{}
	err := h.manager.WithActivePublication(ctx, func(plane runtimehost.PublishedRequestPlane) error {
		bundle, ok := plane.(*GenerationBundle)
		if !ok {
			return errors.New("active generation unavailable")
		}
		ids := bundle.BackendIDs()
		state := &h.process.sharedMutable.backendAdmin
		state.mu.RLock()
		defer state.mu.RUnlock()
		for id, deadline := range state.activeAutomaticLocked() {
			rows = append(rows, management.BackendPolicyExclusion{ID: id, ExpiresAt: deadline, Present: slices.Contains(ids, id)})
		}
		slices.SortFunc(rows, func(a, b management.BackendPolicyExclusion) int { return cmp.Compare(a.ID, b.ID) })
		return nil
	})
	return rows, err
}

// compareScopedRule is the ScopedRules publish order every write site
// maintains sorted, so listing never re-sorts the full rule set.
// Backend-model scopes sort before factory scopes, then by exact key.
func compareScopedRule(a, b b.ScopedRule) int {
	return cmp.Or(
		cmp.Compare(a.FactoryKind, b.FactoryKind), cmp.Compare(a.Backend, b.Backend), cmp.Compare(a.Model, b.Model))
}

// Hold the projection guard until the accepted generation is visible.
func (s *backendAdminState) installBackendProjection(p b.Snapshot) func() {
	p.ScopedRules = slices.Clone(p.ScopedRules)
	slices.SortFunc(p.ScopedRules, compareScopedRule)
	s.mu.Lock()
	s.Snapshot = p
	return s.mu.Unlock
}

func (s *backendAdminState) applyBackendProjection(p b.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Fence != s.Fence || p.Revision <= s.Revision || !maps.Equal(p.Incarnations, s.Incarnations) {
		return
	}
	p.ScopedRules = slices.Clone(p.ScopedRules)
	slices.SortFunc(p.ScopedRules, compareScopedRule)
	s.Snapshot = p
}

// exclusions projects mutable policy against the caller's immutable generation mapping.
func (s *backendAdminState) exclusions(kinds map[string]string) routing.AdminExclusions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := routing.AdminExclusions{
		Backends:      make(map[string]struct{}, len(s.Disabled)),
		BackendModels: make(map[routing.BackendModel]struct{}, len(s.ScopedRules)),
	}
	for id := range s.Disabled {
		out.Backends[id] = struct{}{}
	}
	for id := range s.activeAutomaticLocked() {
		if _, present := kinds[id]; present {
			out.Backends[id] = struct{}{}
		}
	}
	factories := make(map[string]struct{})
	for _, rule := range s.ScopedRules {
		if rule.FactoryKind != "" {
			factories[rule.FactoryKind] = struct{}{}
		} else {
			out.BackendModels[routing.BackendModel{Backend: rule.Backend, Model: rule.Model}] = struct{}{}
		}
	}
	for id, kind := range kinds {
		if _, disabled := factories[kind]; disabled {
			out.Backends[id] = struct{}{}
		}
	}
	return out
}

// exclusionListLocked copies both namespaces at one state revision. Caller holds s.mu.
func (s *backendAdminState) exclusionListLocked() management.BackendExclusionList {
	mode := "process-local"
	if s.Fence.Scope != "" {
		mode = "durable"
	}
	out := management.BackendExclusionList{Durability: mode, Rules: make([]management.BackendExclusionRule, 0, len(s.ScopedRules))}
	for _, rule := range s.ScopedRules {
		out.Rules = append(out.Rules, management.BackendExclusionRule{Backend: rule.Backend, Model: rule.Model, FactoryKind: rule.FactoryKind, Reason: rule.Reason})
	}
	return out
}

func (h *Host) BackendExclusions(ctx context.Context) (management.BackendExclusionList, error) {
	if h.process.backendRuntime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, backendOperationTimeout)
		defer cancel()
	}
	var out management.BackendExclusionList
	err := h.manager.WithActivePublication(ctx, func(plane runtimehost.PublishedRequestPlane) error {
		if _, ok := plane.(*GenerationBundle); !ok {
			return errors.New("active generation unavailable")
		}
		state := &h.process.sharedMutable.backendAdmin
		state.mu.RLock()
		defer state.mu.RUnlock()
		out = state.exclusionListLocked()
		return nil
	})
	return out, err
}

// SetBackendExclusion returns the coherent scoped list after mutation; instance and breaker state are independent.
func (h *Host) SetBackendExclusion(ctx context.Context, rule management.BackendExclusionRule, disabled bool, authMode string) (management.BackendExclusionList, bool, error) {
	var out management.BackendExclusionList
	if h.process.backendRuntime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, backendOperationTimeout)
		defer cancel()
	}
	found := false
	var err error
	valid := rule.Valid(disabled)
	if !valid {
		err = management.ErrInvalidBackendExclusion
	} else {
		err = h.manager.WithActivePublication(ctx, func(plane runtimehost.PublishedRequestPlane) error {
			bundle, ok := plane.(*GenerationBundle)
			if !ok {
				return errors.New("active generation unavailable")
			}
			_, known := bundle.execution.backendKinds[rule.Backend]
			if rule.FactoryKind != "" {
				for _, kind := range bundle.execution.backendKinds {
					if kind == rule.FactoryKind {
						known = true
						break
					}
				}
			}
			state := &h.process.sharedMutable.backendAdmin
			scoped := b.ScopedRule{Backend: rule.Backend, Model: rule.Model, FactoryKind: rule.FactoryKind, Reason: rule.Reason}
			state.mu.RLock()
			retained := rule.FactoryKind != "" && slices.ContainsFunc(state.ScopedRules, func(r b.ScopedRule) bool { return r.FactoryKind == rule.FactoryKind })
			state.mu.RUnlock()
			clearRetained := rule.FactoryKind != "" && !disabled && retained
			if !known && !clearRetained {
				return nil
			}
			found = true
			if r := h.process.backendRuntime; r != nil {
				err := r.mutateDecision(ctx, b.Mutation{Backend: rule.Backend, Model: rule.Model, FactoryKind: rule.FactoryKind, Disabled: disabled, Reason: rule.Reason})
				switch {
				case errors.Is(err, b.ErrFull):
					return management.ErrBackendExclusionsFull
				case errors.Is(err, b.ErrNotFound):
					found = false
					return nil
				case err != nil:
					return errors.Join(management.ErrBackendStateUnavailable, err)
				}
			} else {
				state.mu.Lock()
				err := state.setScopedLocked(scoped, disabled)
				state.mu.Unlock()
				if err != nil {
					return err
				}
			}
			state.mu.RLock()
			defer state.mu.RUnlock()
			out = state.exclusionListLocked()
			return nil
		})
	}
	if h.logger != nil {
		outcome := "updated"
		switch {
		case errors.Is(err, management.ErrInvalidBackendExclusion):
			outcome = "invalid"
		case errors.Is(err, management.ErrBackendExclusionsFull):
			outcome = "capacity"
		case err != nil:
			outcome = "unavailable"
		case !found:
			outcome = "not_found"
		}
		target := rule
		if !valid || !found {
			target = management.BackendExclusionRule{}
		}
		reasonCategory := "absent"
		if rule.Reason != "" {
			reasonCategory = "provided"
		}
		h.logger.InfoContext(ctx, "admin_backend_exclusion", "action", "backend-exclusion", "actor", management.AuditActor(ctx), "auth_mode", authMode,
			"backend", target.Backend, "model", target.Model, "factory_kind", target.FactoryKind, "disabled", disabled, "reason_category", reasonCategory, "outcome", outcome)
	}
	return out, found, err
}

func (s *backendAdminState) setScopedLocked(rule b.ScopedRule, disabled bool) error {
	i, found := slices.BinarySearchFunc(s.ScopedRules, rule, compareScopedRule)
	switch {
	case !disabled && found:
		s.ScopedRules = slices.Delete(s.ScopedRules, i, i+1)
	case !disabled:
	case found:
		s.ScopedRules[i] = rule
	case len(s.ScopedRules) >= maxBackendExclusionRules:
		return management.ErrBackendExclusionsFull
	default:
		s.ScopedRules = slices.Insert(s.ScopedRules, i, rule)
	}
	return nil
}

func backendAdminAcceptance(process *ProcessServices) runtimehost.PublicationAcceptance {
	if process.backendRuntime != nil {
		return process.backendRuntime
	}
	if process.sharedMutable == nil {
		return nil
	}
	return localBackendAcceptance{state: &process.sharedMutable.backendAdmin, log: process.Logger}
}

type localBackendAcceptance struct {
	state *backendAdminState
	log   *slog.Logger
}

func (a localBackendAcceptance) Accept(_ context.Context, req runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error) {
	bundle, ok := req.Plane.(*GenerationBundle)
	if !ok {
		return runtimehost.PublicationReceipt{Outcome: runtimehost.PublicationCommitted}, nil
	}
	a.state.mu.RLock()
	p := a.state.Snapshot
	p.Disabled = maps.Clone(p.Disabled)
	p.Incarnations = maps.Clone(p.Incarnations)
	p.ScopedRules = slices.Clone(p.ScopedRules)
	a.state.mu.RUnlock()
	ids := bundle.BackendIDs()
	var removed []string
	for id := range p.Disabled {
		if !slices.Contains(ids, id) {
			delete(p.Disabled, id)
			removed = append(removed, id)
		}
	}
	p.ScopedRules = slices.DeleteFunc(p.ScopedRules, func(rule b.ScopedRule) bool {
		return rule.Backend != "" && !slices.Contains(ids, rule.Backend)
	})
	return runtimehost.PublicationReceipt{
		Outcome: runtimehost.PublicationCommitted,
		Commit: func(runtimehost.PublishedRequestPlane) func() {
			return a.state.installBackendProjection(p)
		},
		AfterCommit: func() {
			if a.log != nil {
				for _, id := range removed {
					a.log.Info("admin_backend_override_removed", "backend", id, "reason_code", "generation_removed")
				}
			}
		},
	}, nil
}

func (a localBackendAcceptance) Resolve(context.Context, string) (runtimehost.PublicationReceipt, error) {
	return runtimehost.PublicationReceipt{Outcome: runtimehost.PublicationRolledBack}, nil
}

func (h *Host) BackendStates(ctx context.Context) ([]management.BackendState, error) {
	if h.process.backendRuntime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, backendOperationTimeout)
		defer cancel()
	}
	rows := []management.BackendState{}
	err := h.manager.WithActivePublication(ctx, func(plane runtimehost.PublishedRequestPlane) error {
		bundle, ok := plane.(*GenerationBundle)
		if !ok {
			return errors.New("active generation unavailable")
		}
		state := &h.process.sharedMutable.backendAdmin
		state.mu.RLock()
		disabled := maps.Clone(state.Disabled)
		automatic := state.activeAutomaticLocked()
		state.mu.RUnlock()
		ids := bundle.BackendIDs()
		slices.Sort(ids)
		var unhealthy map[string]struct{}
		if e := bundle.execution.executor; e != nil && e.CandidateHealth != nil {
			unhealthy = e.CandidateHealth.UnhealthyCandidateKeys()
		}
		for _, id := range ids {
			row := management.BackendState{ID: id, AdminState: "enabled", BreakerExcluded: []string{}}
			if reason, ok := disabled[id]; ok {
				row.AdminState = "disabled"
				row.Reason = reason
			}
			if deadline, ok := automatic[id]; ok {
				row.PolicyExcluded = true
				row.PolicyExpiresAt = &deadline
			}
			for key := range unhealthy {
				if backendIDFromCandidateKey(key) == id {
					row.BreakerExcluded = append(row.BreakerExcluded, key)
				}
			}
			slices.Sort(row.BreakerExcluded)
			rows = append(rows, row)
		}
		return nil
	})
	return rows, err
}

func (h *Host) SetBackendDisabled(ctx context.Context, id string, disabled bool, reason, authMode string) (bool, error) {
	if h.process.backendRuntime != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, backendOperationTimeout)
		defer cancel()
	}
	found := false
	err := h.manager.WithActivePublication(ctx, func(plane runtimehost.PublishedRequestPlane) error {
		bundle, ok := plane.(*GenerationBundle)
		if !ok {
			return errors.New("active generation unavailable")
		}
		if !slices.Contains(bundle.BackendIDs(), id) {
			return nil
		}
		found = true
		state := &h.process.sharedMutable.backendAdmin
		if r := h.process.backendRuntime; r != nil {
			err := r.mutate(ctx, id, disabled, reason)
			if errors.Is(err, b.ErrNotFound) {
				found = false
				return nil
			}
			if err != nil {
				return errors.Join(management.ErrBackendStateUnavailable, err)
			}
			return nil
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if disabled {
			if state.Disabled == nil {
				state.Disabled = make(map[string]string)
			}
			state.Disabled[id] = reason
		} else {
			delete(state.Disabled, id)
		}
		return nil
	})
	if h.logger != nil {
		outcome := "updated"
		target := id
		if !found {
			outcome = "not_found"
			target = ""
		}
		if err != nil {
			outcome = "unavailable"
		}
		h.logger.InfoContext(ctx, "admin_backend_state", "actor", management.AuditActor(ctx), "auth_mode", authMode, "backend", target, "disabled", disabled, "outcome", outcome)
	}
	return found, err
}

func (h *Host) TerminateBackendBridges(ctx context.Context, id string) (leglifecycle.TerminationResult, error) {
	result, err := h.TerminateExecutions(ctx, func(call leglifecycle.LiveCall) bool { return backendBridgeMatches(call, id) })
	if h.logger != nil {
		h.logger.InfoContext(ctx, "admin_backend_termination", "backend", id, "scopes", result.Scopes, "partial", result.Partial || err != nil)
	}
	return result, err
}

func backendBridgeMatches(call leglifecycle.LiveCall, id string) bool {
	return slices.ContainsFunc(call.BLegs, func(leg leglifecycle.LiveBLeg) bool { return leg.Backend == id && leg.State == "bridged" })
}
