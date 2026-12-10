package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// expires_in is a vendor-controlled JSON integer. The regression this pins: a
// value whose nanosecond product exceeds math.MaxInt64 wrapped to a negative
// duration, so the cached expiry landed in the PAST and every ML call re-exchanged
// the api_key for a new IAM token.
func TestIAMTokenProvider_UnrepresentableExpiresInNeverYieldsPastExpiry(t *testing.T) {
	t.Parallel()
	for _, expiresIn := range []int64{math.MaxInt64, math.MaxInt64/2 + 1, int64(math.MaxInt64) / int64(time.Second)} {
		expiresIn := expiresIn
		var exchanges atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/identity/token" {
				http.NotFound(w, r)
				return
			}
			exchanges.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"access_token": "iam-token", "token_type": "Bearer", "expires_in": %d}`, expiresIn)
		}))
		t.Cleanup(srv.Close)

		tp := NewIAMTokenProvider(srv.URL, "refresh-key", srv.Client())
		if _, err := tp.Token(context.Background()); err != nil {
			t.Fatalf("expires_in=%d: first token failed: %v", expiresIn, err)
		}
		// A past expiry makes the cache look stale, so a second call exchanges
		// again. A representable (even clamped) expiry is reused.
		if _, err := tp.Token(context.Background()); err != nil {
			t.Fatalf("expires_in=%d: second token failed: %v", expiresIn, err)
		}
		if got := exchanges.Load(); got != 1 {
			t.Fatalf("expires_in=%d caused %d exchanges, want the token to be reused", expiresIn, got)
		}
	}
}
