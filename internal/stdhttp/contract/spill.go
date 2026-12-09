package contract

import (
	"context"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/spill"
)

type canonicalSpillKey struct{}

// WithCanonicalSpillLedger lends process storage to canonical HTTP ingress.
// The create pipeline, not the mount, owns the request's spill session.
func WithCanonicalSpillLedger(ctx context.Context, ledger *spill.Ledger) context.Context {
	return context.WithValue(ctx, canonicalSpillKey{}, ledger)
}

func WithCanonicalSpillIngress(next http.Handler, ledger *spill.Ledger) http.Handler {
	if ledger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost || isWebSocketUpgrade(r) {
			r = r.WithContext(WithCanonicalSpillLedger(r.Context(), ledger))
		}
		next.ServeHTTP(w, r)
	})
}

// isWebSocketUpgrade identifies the long-lived GET handshake whose session
// context carries the ledger into each WebSocket create turn.
func isWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func CanonicalSpillLedger(ctx context.Context) *spill.Ledger {
	ledger, _ := ctx.Value(canonicalSpillKey{}).(*spill.Ledger)
	return ledger
}
