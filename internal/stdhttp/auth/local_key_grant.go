package auth

import (
	"context"
	"net/http"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type managementGrantContextKey struct{}

func ManagementGrantFromContext(ctx context.Context) (coreauth.ManagementGrant, bool) {
	g, ok := ctx.Value(managementGrantContextKey{}).(coreauth.ManagementGrant)
	return g, ok
}

// ManagementGrantGuard proves tenant-bound credential provenance; the mounted handler authorizes roles.
func ManagementGrantGuard(providers []httpauth.Provider, next http.Handler) http.Handler {
	var policy *coreauth.PolicyAuthenticator
	var provider *PolicyProvider
	if len(providers) == 1 {
		if provider, _ = providers[0].(*PolicyProvider); provider != nil {
			policy, _ = provider.Auth.(*coreauth.PolicyAuthenticator)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, ok := httpauth.PrincipalFromContext(r.Context())
		if !ok || principal.ID == "" {
			writeGrantError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if view, viewOK := httpauth.ScopeFromContext(r.Context()); viewOK && policy != nil {
			grant, granted := policy.ResolveManagementGrant(r.Context(), provider.inboundMeta(r, DefaultFrontendIDFromRequest(r)), coreauth.ManagementGrantRequest{
				Scope: view, PrincipalID: principal.ID,
				Satisfied: httpauth.SatisfiedLevelFromContext(r.Context()),
			})
			if granted {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), managementGrantContextKey{}, grant)))
				return
			}
		}
		writeGrantError(w, http.StatusForbidden, "forbidden")
	})
}

func writeGrantError(w http.ResponseWriter, status int, category string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(map[string]string{"category": category})
}
