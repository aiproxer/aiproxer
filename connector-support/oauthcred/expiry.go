package oauthcred

import (
	"math"
	"time"
)

// MaxTokenLifetimeSeconds is the largest `expires_in` value a token response may
// carry and still denote a representable expiry.
//
// `expires_in` is a vendor-controlled JSON integer. Multiplying it by
// time.Second before narrowing to time.Duration wraps once the product passes
// math.MaxInt64, and a wrapped product is negative: `now.Add(negative)` yields
// an expiry in the past, so the record is born stale and every request takes the
// refresh path. A token whose lifetime cannot be represented is therefore
// clamped here rather than silently turned into a past or disabled expiry.
//
// About 292 years is far outside any issued token's lifetime while staying
// strictly inside the int64 nanosecond range, so the clamp is reachable only for
// input that no real vendor sends.
const MaxTokenLifetimeSeconds int64 = math.MaxInt64 / int64(time.Second)

// TokenExpiry resolves the expiry of an access token from a token response's
// `expires_in` seconds and the caller's fallback for a non-positive value.
//
// A non-positive `expiresIn` selects fallback, which preserves each connector's
// own documented default. A positive value is clamped to the representable
// lifetime: the conversion to time.Duration can no longer wrap, so the returned
// expiry is always after now and never a silently disabled refresh.
func TokenExpiry(now time.Time, expiresIn int64, fallback time.Duration) time.Time {
	if expiresIn <= 0 {
		return now.Add(fallback)
	}
	seconds := expiresIn
	if seconds > MaxTokenLifetimeSeconds {
		seconds = MaxTokenLifetimeSeconds
	}
	return now.Add(time.Duration(seconds) * time.Second)
}
