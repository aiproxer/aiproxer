package geoip

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
)

// Observer receives finite-label decision outcomes without request-controlled data.
type Observer interface {
	Decision(reason coregeoip.Reason, allow bool)
}

// Input is the generation-scoped, non-owning GeoIP gate projection.
type Input struct {
	Policy   *coregeoip.Policy
	Lookup   coregeoip.CountryLookup
	Resolver ResolverConfig
	Observer Observer
}

// Middleware returns the early ingress gate. A nil policy is a structural
// disabled fast path: no client resolution, lookup, or policy evaluation occurs.
func Middleware(in Input, next http.Handler) http.Handler {
	if in.Policy == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, snapshotted := execctx.SourceAddr(r.Context())
		if !snapshotted {
			var err error
			addr, err = ResolveClientIP(r, in.Resolver)
			if err != nil {
				record(in.Observer, coregeoip.ReasonClientIPError, false)
				forbidden(w)
				return
			}
		}
		decision := in.Policy.Evaluate(addr, in.Lookup)
		record(in.Observer, decision.Reason, decision.Allow)
		if !decision.Allow {
			forbidden(w)
			return
		}
		if !snapshotted {
			r = r.WithContext(execctx.WithSourceAddr(r.Context(), addr))
		}
		next.ServeHTTP(w, r)
	})
}

// SnapshotSource supplies attribution when neither early policy gate resolves it.
// Failed attribution alone does not reject requests.
func SnapshotSource(cfg ResolverConfig, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := execctx.SourceAddr(r.Context()); !ok {
			if addr, err := ResolveClientIP(r, cfg); err == nil {
				r = r.WithContext(execctx.WithSourceAddr(r.Context(), addr))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func record(observer Observer, reason coregeoip.Reason, allow bool) {
	if observer != nil {
		observer.Decision(reason, allow)
	}
}

func forbidden(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("Forbidden\n"))
}
