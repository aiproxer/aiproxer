package contract_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func TestWithCanonicalSpillIngress_LendsLedgerToWebSocketHandshake(t *testing.T) {
	ledger := spill.NewLedger()
	var got *spill.Ledger
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = contract.CanonicalSpillLedger(r.Context())
	})
	handler := contract.WithCanonicalSpillIngress(next, ledger)

	t.Run("websocket GET", func(t *testing.T) {
		got = nil
		req := httptest.NewRequest(http.MethodGet, "/openresponses/v1/responses", nil)
		req.Header.Set("Upgrade", "websocket")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		if got != ledger {
			t.Fatal("WebSocket handshake did not receive the canonical spill ledger")
		}
	})

	t.Run("ordinary GET", func(t *testing.T) {
		got = ledger
		req := httptest.NewRequest(http.MethodGet, "/openresponses/v1/responses", nil)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		if got != nil {
			t.Fatal("ordinary GET received a spill ledger")
		}
	})

	t.Run("POST", func(t *testing.T) {
		got = nil
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", nil)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		if got != ledger {
			t.Fatal("POST did not receive the canonical spill ledger")
		}
	})
}
