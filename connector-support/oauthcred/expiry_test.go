package oauthcred_test

import (
	"math"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connector-support/oauthcred"
)

// A vendor-controlled expires_in is an int64 read straight from JSON. The
// regression this pins: a value whose nanosecond product exceeds math.MaxInt64
// wrapped to a negative duration, so now.Add produced an expiry in the PAST and
// the record was born stale. Every request then took the refresh path.
func TestTokenExpiry_UnrepresentableLifetimeNeverYieldsPastExpiry(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0).UTC()
	for _, seconds := range []int64{
		oauthcred.MaxTokenLifetimeSeconds,
		oauthcred.MaxTokenLifetimeSeconds + 1,
		math.MaxInt64,
		math.MaxInt64 / 2,
	} {
		got := oauthcred.TokenExpiry(now, seconds, time.Hour)
		if !got.After(now) {
			t.Fatalf("expires_in=%d produced expiry %v, which is not after %v", seconds, got, now)
		}
		if got.After(now.Add(time.Duration(oauthcred.MaxTokenLifetimeSeconds) * time.Second)) {
			t.Fatalf("expires_in=%d produced expiry %v beyond the representable clamp", seconds, got)
		}
	}
}

// A representable lifetime must be kept exactly; clamping must not become a
// general policy that shortens ordinary tokens.
func TestTokenExpiry_KeepsRepresentableLifetimeExactly(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0).UTC()
	for _, seconds := range []int64{1, 3600, 7200, 30 * 24 * 60 * 60} {
		if got, want := oauthcred.TokenExpiry(now, seconds, 6*time.Hour), now.Add(time.Duration(seconds)*time.Second); !got.Equal(want) {
			t.Fatalf("expires_in=%d produced %v, want %v", seconds, got, want)
		}
	}
}

// A non-positive value selects the caller's documented fallback, so each
// connector keeps its own default instead of a shared guess.
func TestTokenExpiry_NonPositiveUsesCallerFallback(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0).UTC()
	for _, seconds := range []int64{0, -1, math.MinInt64} {
		if got, want := oauthcred.TokenExpiry(now, seconds, 6*time.Hour), now.Add(6*time.Hour); !got.Equal(want) {
			t.Fatalf("expires_in=%d produced %v, want fallback %v", seconds, got, want)
		}
	}
}
