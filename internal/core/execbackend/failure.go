package execbackend

import "errors"

// ErrResourceExhausted identifies a provider usage or rate limit, not proxy billing.
var ErrResourceExhausted = errors.New("upstream usage or rate limit reached")

// ErrUpstreamAuthentication identifies a missing or invalid backend credential, not a client login failure.
var ErrUpstreamAuthentication = errors.New("upstream authentication required; check the backend login or credentials")

// ErrUpstreamPermissionDenied identifies a committed attempt terminated by the backend permission policy.
var ErrUpstreamPermissionDenied = errors.New("backend permission denied")
