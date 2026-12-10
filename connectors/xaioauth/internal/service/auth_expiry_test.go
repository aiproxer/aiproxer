package service

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// expires_in is a vendor-controlled JSON integer. The regression this pins: a
// value whose nanosecond product exceeds math.MaxInt64 wrapped to a negative
// duration, so the computed expiry landed in the PAST and the record was born
// stale, making every request take the refresh path.
func TestXAIOAuthRefresher_UnrepresentableExpiresInNeverYieldsPastExpiry(t *testing.T) {
	t.Parallel()
	for _, expiresIn := range []int64{math.MaxInt64, math.MaxInt64/2 + 1, int64(math.MaxInt64) / int64(time.Second)} {
		expiresIn := expiresIn
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"token_endpoint": "http://" + r.Host + "/oauth2/token"})
			case "/oauth2/token":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "mock-access-token",
					"refresh_token": "mock-refresh-token",
					"expires_in":    expiresIn,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		refresher := &XAIOAuthRefresher{IssuerURL: srv.URL, ClientID: "test-client-123", HTTPClient: srv.Client()}
		start := time.Now().UTC()
		_, _, expiry, err := refresher.Refresh(context.Background(), "old-refresh")
		if err != nil {
			t.Fatalf("expires_in=%d: Refresh: %v", expiresIn, err)
		}
		if !expiry.After(start) {
			t.Fatalf("expires_in=%d produced expiry %v, which is not after %v", expiresIn, expiry, start)
		}
	}
}
