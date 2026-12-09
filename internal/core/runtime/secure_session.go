package runtime

import (
	"context"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// SecureSessionRecorder is an alias for the secure-session gate recording port implemented by [app.Recorder].
type SecureSessionRecorder = app.GateRecording

func principalRefFromView(p execview.PrincipalView) domain.PrincipalRef {
	r := domain.PrincipalRef{ID: strings.TrimSpace(p.ID)}
	if len(p.Claims) == 0 {
		return r
	}
	if v := strings.TrimSpace(p.Claims["issuer"]); v != "" {
		r.Issuer = v
	}
	if v := strings.TrimSpace(p.Claims["tenant"]); v != "" {
		r.Tenant = v
	}
	return r
}

func principalRefFromScope(p execview.PrincipalView, s scope.PrincipalScopeView) domain.PrincipalRef {
	r := principalRefFromView(p)
	if s.TenantID.IsKnown() {
		r.Tenant = strings.TrimSpace(s.TenantID.String())
	}
	return r
}

// AdminTargetVerifier combines an exact principal authority with the same
// secure-session ownership projection used for admitted turns.
func AdminTargetVerifier(verify func(scope.PrincipalScopeView) (scope.PrincipalScopeView, bool), store app.Store) func(context.Context, scope.PrincipalScopeView, string) (policydecision.TurnFacts, bool) {
	if verify == nil {
		return nil
	}
	return func(ctx context.Context, target scope.PrincipalScopeView, sessionID string) (policydecision.TurnFacts, bool) {
		s, ok := verify(target)
		if !ok {
			return policydecision.TurnFacts{}, false
		}
		f := policydecision.TurnFacts{Scope: s}
		if sessionID == "" {
			return f, true
		}
		if store == nil {
			return policydecision.TurnFacts{}, false
		}
		rec, err := store.LoadByID(ctx, domain.SessionID(sessionID))
		if err != nil || string(rec.SessionID) != sessionID || rec.Owner != principalRefFromScope(s.Principal(), s) {
			return policydecision.TurnFacts{}, false
		}
		f.SessionKnown, f.SessionID, f.SessionTenant, f.SessionIssuer, f.SessionPrincipal, f.SessionWorkspace = true, sessionID, rec.Owner.Tenant, rec.Owner.Issuer, rec.Owner.ID, rec.Workspace.ID
		return f, true
	}
}

func (e *Executor) secureSessionForAttempt() *app.Manager {
	if e == nil || e.SecureSession == nil {
		return nil
	}
	return e.SecureSession
}
