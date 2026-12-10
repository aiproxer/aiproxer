package configreload

import (
	"context"
	"errors"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func blockedCallMatcher(key coreauth.BlockKey) func(leglifecycle.LiveCall) bool {
	return func(call leglifecycle.LiveCall) bool {
		if key.Qualifier != (scope.Qualifier{}) && ((key.Kind == coreauth.TenantBlock && !call.TenantKnown) || (key.Kind == coreauth.DepartmentBlock && !call.DepartmentKnown)) {
			return false
		}
		if !key.Qualifier.Matches(scopeViewFromFacts(call.LiveFacts)) {
			return false
		}
		// Keep the original target namespace; only the qualification has been
		// checked above. Legacy zero-qualified matching remains unchanged.
		target := key
		target.Qualifier = scope.Qualifier{}
		return target.Matches(call.Principal, call.Credential, call.Tenant, call.Department)
	}
}

func terminateBlockedCalls(ctx context.Context, coord ReloadCoordinator, key coreauth.BlockKey) (leglifecycle.TerminationResult, error) {
	terminator, ok := coord.(liveExecutionTerminator)
	if !ok {
		return leglifecycle.TerminationResult{}, errors.New("termination unavailable")
	}
	return terminator.TerminateExecutions(ctx, blockedCallMatcher(key))
}
