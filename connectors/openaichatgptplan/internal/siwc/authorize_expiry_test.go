package siwc

import (
	"math"
	"testing"
	"time"
)

// expires_in is a vendor-controlled JSON integer. The regression this pins: a
// value whose nanosecond product exceeds math.MaxInt64 wrapped to a negative
// duration, so the recorded expiry landed in the PAST. A credential the provider
// had just issued then looked expired and was renewed immediately, on an endpoint
// whose refresh grant rotates the refresh token.
func TestAuthorizerExpiry_UnrepresentableExpiresInNeverYieldsPastExpiry(t *testing.T) {
	t.Parallel()
	a := &Authorizer{config: AuthorizerConfig{Now: func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }}}
	now := a.now()
	for _, expiresIn := range []int64{math.MaxInt64, math.MaxInt64/2 + 1, int64(math.MaxInt64) / int64(time.Second)} {
		got := a.expiry(TokenResponse{ExpiresIn: expiresIn})
		if got.IsZero() {
			t.Fatalf("expires_in=%d produced a zero expiry, which flattens a stated lifetime", expiresIn)
		}
		if !got.After(now) {
			t.Fatalf("expires_in=%d produced expiry %v, which is not after %v", expiresIn, got, now)
		}
	}
}

// The connector deliberately invents no lifetime the provider did not state.
func TestAuthorizerExpiry_UnstatedLifetimeStaysZero(t *testing.T) {
	t.Parallel()
	a := &Authorizer{config: AuthorizerConfig{Now: func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }}}
	for _, expiresIn := range []int64{0, -1} {
		if got := a.expiry(TokenResponse{ExpiresIn: expiresIn}); !got.IsZero() {
			t.Fatalf("expires_in=%d produced expiry %v, want the zero unknown lifetime", expiresIn, got)
		}
	}
}

// A representable lifetime is kept exactly.
func TestAuthorizerExpiry_KeepsRepresentableLifetimeExactly(t *testing.T) {
	t.Parallel()
	a := &Authorizer{config: AuthorizerConfig{Now: func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }}}
	now := a.now()
	for _, expiresIn := range []int64{1, 3600, 7200} {
		if got, want := a.expiry(TokenResponse{ExpiresIn: expiresIn}), now.Add(time.Duration(expiresIn)*time.Second); !got.Equal(want) {
			t.Fatalf("expires_in=%d produced %v, want %v", expiresIn, got, want)
		}
	}
}
