// Package management defines the neutral management authorization contract:
// typed operations, immutable authenticated grants, and the optional
// authorizer seam consumed by the protected management listener. It carries
// no credential provisioning or organizational policy.
package management

import (
	"errors"
	"net/http"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// Operation distinguishes management capabilities for authorization.
type Operation string

// Management operations classified by the protected listener dispatch.
const (
	OpReadCalls       Operation = "read_calls"
	OpWithdrawCalls   Operation = "withdraw_calls"
	OpManageIdentity  Operation = "manage_identity"
	OpManageSessions  Operation = "manage_sessions"
	OpGlobalControl   Operation = "global_control"
	OpControlFallback Operation = "control_fallback"
)

// ErrNotAuthenticated reports unknown or missing management credentials.
var ErrNotAuthenticated = errors.New("management: not authenticated")

// ErrForbidden reports authenticated credentials denied for an operation.
var ErrForbidden = errors.New("management: forbidden")

// Grant is one immutable authenticated management authority: a safe
// operator identity and its scope. The zero Grant is never authority.
type Grant struct {
	Actor string
	Scope scope.Qualifier
}

// Valid reports whether g carries a safe nonempty actor and a valid scope.
// The actor uses the same safe scope-identifier rule as tenant values so
// audit attribution can never carry path separators or control material.
func (g Grant) Valid() bool {
	return scope.IsSafeScopeID(g.Actor) && g.Scope.Valid()
}

// Authorizer replaces legacy management credential checks and must authenticate
// both global and scoped callers. It returns a valid grant on success,
// ErrNotAuthenticated for unknown credentials, or ErrForbidden for a denied
// operation. A valid grant alongside ErrForbidden supplies denial attribution.
// Additional operations must return the same actor and scope as the first grant.
// For OpControlFallback, ErrNotAuthenticated or a valid unrestricted grant passes
// to the fallback's own authentication stack; all other results deny access.
type Authorizer interface {
	Authorize(*http.Request, Operation) (Grant, error)
}
