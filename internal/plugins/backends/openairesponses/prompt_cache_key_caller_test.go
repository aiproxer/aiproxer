package openairesponses_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// TestParamsForCall_PromptCacheKeyCarrierLeavesCallerIntact pins the
// sharing contract that streamjson's copy-on-write Project (#3135) relies
// on: after Project, the projected call shares SemanticExtensions backing
// with the caller's call, so legacyViewForCall's removal of the
// prompt_cache_key carrier must not write through that backing (in-place
// slices.DeleteFunc shifts and zeroes the shared array).
func TestParamsForCall_PromptCacheKeyCarrierLeavesCallerIntact(t *testing.T) {
	data, err := json.Marshal("semantic-key")
	require.NoError(t, err)
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("x", 8<<10)}}}},
		SemanticExtensions: []aipapi.SemanticExtension{{
			Namespace: "aip", Type: "prompt_cache_key", Implementor: "proxy",
			Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue, Data: data,
		}},
	}
	want := aipapi.CloneCall(call)

	p, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}})
	require.NoError(t, err)
	require.Equal(t, "semantic-key", p.PromptCacheKey.Value)
	require.Equal(t, want.SemanticExtensions, call.SemanticExtensions,
		"ParamsForCall mutated the caller's SemanticExtensions through shared backing")
}
