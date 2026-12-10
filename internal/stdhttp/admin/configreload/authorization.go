package configreload

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// authorizeOp authorizes one request for one management operation named by
// the calling handler: every primary handler passes its own explicit
// operation, so there is no second route parser to drift from dispatch.
// Without an attached authorizer it preserves the legacy authentication
// behavior and yields the explicit unrestricted management grant. With an
// attached authorizer every denial fails closed: unknown credentials get 401
// and authenticated denials get 403, never the legacy global actor. A valid
// grant returned alongside ErrForbidden is preserved for denial attribution
// even though the request is denied.
func (h *Handler) authorizeOp(w http.ResponseWriter, r *http.Request, op management.Operation) (management.Grant, bool) {
	if h.opts.Authorizer == nil {
		if !h.authorize(w, r) {
			return management.Grant{}, false
		}
		return management.Grant{Actor: "management-api"}, true
	}
	grant, err := h.opts.Authorizer.Authorize(r, op)
	if err != nil {
		safe := management.Grant{}
		if grant.Valid() {
			safe = grant
		}
		if errors.Is(err, management.ErrNotAuthenticated) {
			h.auditDenial(r, op, "unauthenticated", management.Grant{})
			writeCategory(w, http.StatusUnauthorized, "unauthorized")
		} else {
			h.auditDenial(r, op, "forbidden", safe)
			writeCategory(w, http.StatusForbidden, "forbidden")
		}
		return safe, false
	}
	if !grant.Valid() {
		h.auditDenial(r, op, "forbidden", management.Grant{})
		writeCategory(w, http.StatusForbidden, "forbidden")
		return management.Grant{}, false
	}
	if !grantSupportsOperation(grant, op) {
		h.auditDenial(r, op, "forbidden", grant)
		writeCategory(w, http.StatusForbidden, "forbidden")
		return grant, false
	}
	return grant, true
}

// Qualified consumers exist for reads, withdrawal and the contained owned
// identity/session block controls. Every other operation stays global-only.
func grantSupportsOperation(grant management.Grant, op management.Operation) bool {
	return grant.Scope.Tenant.IsUnknown() ||
		op == management.OpReadCalls ||
		op == management.OpWithdrawCalls ||
		op == management.OpManageIdentity ||
		op == management.OpManageSessions
}

// auditDenial records one authorization denial with fixed operation/outcome
// and the safe authenticated identity only. Raw errors, token bytes and
// request bodies are never logged; an unknown or invalid grant contributes
// no actor attribution, so a denial log can never fabricate an authenticated
// actor.
func (h *Handler) auditDenial(r *http.Request, op management.Operation, outcome string, grant management.Grant) {
	log := h.log
	if log == nil {
		log = slog.Default()
	}
	attrs := []any{"action", "authorize", "operation", string(op), "outcome", outcome}
	if grant.Valid() {
		attrs = append(attrs, "actor", grant.Actor)
		if grant.Scope.Tenant.IsKnown() {
			attrs = append(attrs, "tenant", grant.Scope.Tenant.Value)
		}
		if grant.Scope.Department.IsKnown() {
			attrs = append(attrs, "department", grant.Scope.Department.Value)
		}
	}
	log.InfoContext(r.Context(), "management authorization denial", attrs...)
}

// grantAuditAttrs attributes a mutation audit to the frozen safe grant
// actor/scope rather than a hardcoded global identity: the zero (global)
// grant keeps the existing management-api actor, while a delegated grant
// contributes its safe actor and known tenant/department. Raw credentials,
// token bytes and request bodies never appear: grants carry none.
func grantAuditAttrs(grant management.Grant, mode AuthMode) []any {
	attrs := []any{"actor", grant.Actor, "auth_mode", mode}
	if grant.Scope.Tenant.IsKnown() {
		attrs = append(attrs, "tenant", grant.Scope.Tenant.Value)
	}
	if grant.Scope.Department.IsKnown() {
		attrs = append(attrs, "department", grant.Scope.Department.Value)
	}
	return attrs
}

type auditActorKey struct{}

func withAuditActor(ctx context.Context, grant management.Grant) context.Context {
	return context.WithValue(ctx, auditActorKey{}, grant.Actor)
}

// AuditActor returns authenticated request attribution, not authorization.
// Direct Host callers retain the legacy management actor.
func AuditActor(ctx context.Context) string {
	if actor, ok := ctx.Value(auditActorKey{}).(string); ok {
		return actor
	}
	return "management-api"
}

// authorizeAdditional authorizes a second operation decoded from the request
// body against the frozen grant: the returned actor and scope must be
// identical, so a second check may never widen the frozen authority.
func (h *Handler) authorizeAdditional(w http.ResponseWriter, r *http.Request, frozen management.Grant, op management.Operation) bool {
	if !frozen.Valid() {
		h.auditDenial(r, op, "forbidden", management.Grant{})
		writeCategory(w, http.StatusForbidden, "forbidden")
		return false
	}
	if h.opts.Authorizer == nil {
		return true
	}
	grant, err := h.opts.Authorizer.Authorize(r, op)
	if err != nil || grant != frozen || !grantSupportsOperation(grant, op) {
		if errors.Is(err, management.ErrNotAuthenticated) {
			h.auditDenial(r, op, "unauthenticated", frozen)
			writeCategory(w, http.StatusUnauthorized, "unauthorized")
		} else {
			h.auditDenial(r, op, "forbidden", frozen)
			writeCategory(w, http.StatusForbidden, "forbidden")
		}
		return false
	}
	return true
}

// scopeViewFromFacts projects trusted LiveFacts knownness onto the neutral
// scope view: unknown dimensions stay unknown (never invented from payload
// strings), and known-empty stays known-empty (never authority for a
// delegate). It mirrors runtime.liveFacts, which sets Known flags from the
// trusted principal scope.
func scopeViewFromFacts(facts leglifecycle.LiveFacts) scope.PrincipalScopeView {
	view := scope.PrincipalScopeView{}
	if facts.TenantKnown {
		view.TenantID = scope.Known(facts.Tenant)
	}
	if facts.DepartmentKnown {
		view.DepartmentID = scope.Known(facts.Department)
	}
	return view
}

// grantAuthorizesFacts reports whether grant covers one original observation.
// The zero-scoped (global) grant is identity: it authorizes every view, so
// unattached legacy callers keep their existing behavior exactly.
func grantAuthorizesFacts(grant management.Grant, facts leglifecycle.LiveFacts) bool {
	if grant.Scope.Tenant.IsUnknown() {
		return true
	}
	return grant.Scope.Matches(scopeViewFromFacts(facts))
}

// qualifyLiveCalls pre-filters original observations by grant authority
// before any grouping, ordering, page budgets, or candidate selection. The
// shared matchingTurn/user-filter contract still applies downstream on the
// same observation, so caller filters stay selectors, never authority.
func qualifyLiveCalls(calls []leglifecycle.LiveCall, grant management.Grant) []leglifecycle.LiveCall {
	if grant.Scope.Tenant.IsUnknown() {
		return calls
	}
	qualified := make([]leglifecycle.LiveCall, 0, len(calls))
	for _, call := range calls {
		if grantAuthorizesFacts(grant, call.LiveFacts) {
			qualified = append(qualified, call)
		}
	}
	return qualified
}

// qualifyVisibilityView pre-filters every source's original observations by
// grant authority before grouping, activity computation, page budgets, or
// watch signatures. Foreign-only sources are dropped without their
// identifiers, payloads, row counts, or revisions leaking into metadata;
// retained mixed sources keep their authorized rows and identity but their
// Revision is redacted to zero for delegates, so a foreign-only update that
// bumps the shared source Revision cannot move the delegated watch digest
// or leak foreign activity through metadata. Global raw revisions are
// preserved exactly. Coarse scope/coverage survive, and coarse unhealthy
// signals from dropped or empty-unhealthy data force partial status without
// naming the source, so hidden foreign payloads can never prove idle while
// genuine shared health changes still move the status. The input view is
// never mutated: cluster views share their cache generation, so filtering
// allocates fresh observation slices. Presence (active/idle/unknown) is
// recomputed downstream by the untouched listCallSessions over the qualified
// view.
func qualifyVisibilityView(values leglifecycle.VisibilityView, grant management.Grant) leglifecycle.VisibilityView {
	if grant.Scope.Tenant.IsUnknown() {
		return values
	}
	droppedUnhealthy := false
	sourceUnhealthy := func(source leglifecycle.VisibilitySource) bool {
		return source.Truncated || source.ActivityUnknown || source.Status != "fresh"
	}
	qualified := make([]leglifecycle.VisibilitySource, 0, len(values.Sources))
	for _, source := range values.Sources {
		if len(source.Observations) == 0 {
			if sourceUnhealthy(source) {
				droppedUnhealthy = true
			}
			continue
		}
		kept := make([]leglifecycle.ObservationValue, 0, len(source.Observations))
		for _, v := range source.Observations {
			if grantAuthorizesFacts(grant, v.Call.LiveFacts) {
				kept = append(kept, v)
			} else if v.Truncated || v.Redacted || sourceUnhealthy(source) {
				droppedUnhealthy = true
			}
		}
		if len(kept) == 0 {
			if sourceUnhealthy(source) {
				droppedUnhealthy = true
			}
			continue
		}
		// Snapshot-relative source-local ordinals hide the process-wide counter.
		// Rank before ordinary filters; membership changes may renumber rows.
		slices.SortFunc(kept, func(a, b leglifecycle.ObservationValue) int { return cmp.Compare(a.ID, b.ID) })
		for i := range kept {
			kept[i].ID = uint64(i + 1)
		}
		source.Observations = kept
		source.Revision = 0
		qualified = append(qualified, source)
	}
	values.Sources = qualified
	if droppedUnhealthy && values.Status == "ok" {
		values.Status = "partial"
	}
	return values
}

// guardControlFallback wraps the host-restricted control-plane fallback. Only
// the intentionally separately authenticated path passes through untouched:
// unknown credentials keep the fallback's existing authentication stack, and
// a valid unrestricted grant proceeds to it. Recognized delegated grants,
// invalid grants and unexpected policy errors all fail closed with 403 before
// the fallback runs. Without an attached authorizer the fallback is mounted
// directly, exactly as before.
func (h *Handler) guardControlFallback(next http.Handler) http.Handler {
	if h.opts.Authorizer == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant, err := h.opts.Authorizer.Authorize(r, management.OpControlFallback)
		if err == nil {
			if !grant.Valid() {
				h.auditDenial(r, management.OpControlFallback, "forbidden", management.Grant{})
				writeCategory(w, http.StatusForbidden, "forbidden")
				return
			}
			if grant.Scope.Tenant.IsKnown() {
				h.auditDenial(r, management.OpControlFallback, "forbidden", grant)
				writeCategory(w, http.StatusForbidden, "forbidden")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if errors.Is(err, management.ErrNotAuthenticated) {
			next.ServeHTTP(w, r)
			return
		}
		safe := management.Grant{}
		if grant.Valid() {
			safe = grant
		}
		h.auditDenial(r, management.OpControlFallback, "forbidden", safe)
		writeCategory(w, http.StatusForbidden, "forbidden")
	})
}
