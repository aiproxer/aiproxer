package runtimebundle

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestConnectorRuntimePolicy_SmallIngressPreservesInvocationAllowance(t *testing.T) {
	t.Parallel()
	policy := connectorRuntimePolicy(backendplugin.RuntimePolicy{}, 128<<10)
	if got := policy.ClientFrameCeiling(); got != 1<<20 {
		t.Fatalf("connector invocation allowance = %d, want %d", got, 1<<20)
	}
}
