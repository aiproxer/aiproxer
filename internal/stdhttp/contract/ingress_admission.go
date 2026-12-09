package contract

import (
	"context"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type ingressAdmissionKey struct{}

// BoundIngressAdmission is the optional admission capability bound to one
// authenticated transport. Established WebSockets retain the same trusted
// scope across turns; neither the frame nor the decoded request supplies it.
type BoundIngressAdmission func(context.Context, usagelimit.IngressOperation) (usagelimit.IngressReceipt, error)

// WithIngressAdmission belongs inside the completed transport-auth chain,
// before the mux. The nil port leaves the handler graph unchanged.
func WithIngressAdmission(admit usagelimit.IngressAdmission, next http.Handler) http.Handler {
	if admit == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		view, _ := scope.ScopeFromContext(r.Context())
		source, _ := execctx.SourceAddr(r.Context())
		level := httpauth.SatisfiedLevelFromContext(r.Context())
		principal, ok := httpauth.PrincipalFromContext(r.Context())
		if !ok || !view.PrincipalID.IsKnown() || principal.ID != view.PrincipalID.String() {
			level = ""
		}
		bound := BoundIngressAdmission(func(ctx context.Context, operation usagelimit.IngressOperation) (usagelimit.IngressReceipt, error) {
			return admit(ctx, usagelimit.IngressAdmissionInput{Scope: view, Source: source, AuthLevel: level, Operation: operation})
		})
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ingressAdmissionKey{}, bound)))
	})
}

func IngressAdmissionFromContext(ctx context.Context) BoundIngressAdmission {
	bound, _ := ctx.Value(ingressAdmissionKey{}).(BoundIngressAdmission)
	return bound
}

type ingressAcceptanceKey struct{}

func WithIngressAcceptance(ctx context.Context, accept func(usagelimit.IngressAcceptance)) context.Context {
	if accept == nil {
		return ctx
	}
	return context.WithValue(ctx, ingressAcceptanceKey{}, accept)
}

func IngressAcceptanceFromContext(ctx context.Context) func(usagelimit.IngressAcceptance) {
	accept, _ := ctx.Value(ingressAcceptanceKey{}).(func(usagelimit.IngressAcceptance))
	return accept
}

func NotifyIngressAccepted(ctx context.Context, kind usagelimit.IngressAcceptance) {
	if accept := IngressAcceptanceFromContext(ctx); accept != nil {
		accept(kind)
	}
}
