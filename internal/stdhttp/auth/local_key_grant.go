package auth

import (
	"context"
	"net/http"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type localKeyGrantContextKey struct{}

func LocalKeyGrantFromContext(ctx context.Context) (coreauth.LocalKeyGrant, bool) {
	g, ok := ctx.Value(localKeyGrantContextKey{}).(coreauth.LocalKeyGrant)
	return g, ok
}

func LocalKeyGrantGuard(providers []httpauth.Provider, next http.Handler) http.Handler {
	var verify func(scope.PrincipalScopeView, string, string) (coreauth.LocalKeyGrant, bool)
	if len(providers) == 1 {
		if p, ok := providers[0].(*PolicyProvider); ok && p != nil && p.Policy.HandlerKind == sdkauth.HandlerLocalAPIKey && p.Policy.RequiredLevel == sdkauth.LevelAPIKey {
			policy, _ := p.Auth.(*coreauth.PolicyAuthenticator)
			verify = policy.LocalKeyGrantVerifier()
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		principal, ok := httpauth.PrincipalFromContext(ctx)
		if !ok || principal.ID == "" {
			writeGrantError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		v, scopeOK := httpauth.ScopeFromContext(ctx)
		attribution, keyOK := httpauth.IngressAttributionFromContext(ctx)
		if verify != nil && scopeOK && keyOK && httpauth.SatisfiedLevelFromContext(ctx) == sdkauth.LevelAPIKey {
			if grant, ok := verify(v, principal.ID, attribution.KeyID); ok {
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, localKeyGrantContextKey{}, grant)))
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
