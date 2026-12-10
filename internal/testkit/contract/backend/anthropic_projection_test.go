package backend_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Serializer-only tests must cross the same authority adaptation seam as runtime.
func legacyAnthropicCall(t *testing.T, call *aipapi.Call) *aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1, aipapi.ReasoningDialectAnthropicRedactedThinkingV1}})
	target.SupportedExtensions = aipapi.DeriveProtocolRequirements(*call).ExtensionTypes
	adapted, err := aipapi.AdaptCallForCandidate(*call, target)
	require.NoError(t, err)
	return &adapted
}
