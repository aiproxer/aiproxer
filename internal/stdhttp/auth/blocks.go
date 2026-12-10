package auth

import (
	"net/http"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

func BlockAdmission(set *coreauth.BlockSet, providers []httpauth.Provider, next http.Handler) http.Handler {
	if set == nil {
		return next
	}
	renderer := &PolicyProvider{}
	for _, p := range providers {
		if policy, ok := p.(*PolicyProvider); ok && policy != nil {
			renderer = policy
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		view, ok := httpauth.ScopeFromContext(ctx)
		if !ok {
			if principal, known := httpauth.PrincipalFromContext(ctx); known {
				view = coreauth.ScopeFromLegacyPrincipal(principal)
				ok = true
			}
		}
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		ctx = coreauth.WithBlockAdmission(ctx, set, view)
		if coreauth.BlockedAdmission(ctx) {
			frontend := DefaultFrontendIDFromRequest(r)
			d := sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "forbidden"}
			meta := sdkauth.InboundCallMeta{Frontend: frontend, Path: r.URL.Path}
			rendered := renderer.callRenderer(ctx, frontend, &meta, d, sdkauth.AuthDecisionEvent{Frontend: frontend}, http.StatusForbidden)
			rendered.Status = http.StatusForbidden
			rendered.Headers = nil
			writeTermination(ctx, nil, w, resultFromRender(rendered, d.Outcome))
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
