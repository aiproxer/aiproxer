package feature_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/localturn"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
)

const standardPlaneCount = 28

var standardPlaneIDs = map[string]struct{}{
	"submit_hooks":                          {},
	"request_part_hooks":                    {},
	"response_part_hooks":                   {},
	"tool_reactors":                         {},
	"session_openers":                       {},
	"workspace_resolvers":                   {},
	"tool_catalog_filters":                  {},
	"tool_call_policies":                    {},
	"tool_call_finalizers":                  {},
	"tool_call_finalization_max_args_bytes": {},
	"request_transforms":                    {},
	"pre_request_handlers":                  {},
	"route_hint_providers":                  {},
	"completion_gates":                      {},
	"attempt_transforms":                    {},
	"stream_observer_factories":             {},
	"traffic_observers":                     {},
	"usage_observers":                       {},
	"raw_capture_sinks":                     {},
	"traffic_redactors":                     {},
	"compaction_observers":                  {},
	"compaction_preservers":                 {},
	"secret_guards":                         {},
	"secret_guard_execution":                {},
	"local_turn_handlers":                   {},
	"terminal_decision_provider":            {},
	"session_classifier":                    {},
	"control_tool_provider":                 {},
}

// The serving manifest must declare the full set of standard planes.
func TestStandardPlanes_Census(t *testing.T) {
	t.Parallel()

	planes := feature.StandardPlanes
	require.Len(t, planes, standardPlaneCount,
		"standard plane count changed: update the standard plane census deliberately")

	require.NoError(t, feature.ValidateManifest(planes...),
		"StandardPlanes must pass manifest validation")

	seen := make(map[string]struct{}, len(planes))
	for _, decl := range planes {
		id := decl.PlaneID()
		t.Logf("plane: %s", id)
		_, dup := seen[id]
		require.False(t, dup, "duplicate plane ID in StandardPlanes: %s", id)
		seen[id] = struct{}{}
		require.NoError(t, decl.ValidateDeclaration(),
			"plane %s must pass declaration validation", id)
		_, declared := standardPlaneIDs[id]
		require.True(t, declared, "unexpected standard plane %q", id)
	}

	// The census table must not carry stale entries for planes that no longer
	// exist (rename/removal fails closed in both directions).
	require.Len(t, standardPlaneIDs, len(planes),
		"census table drifted from StandardPlanes: remove stale entries")

	// Requirement 5.4 named planes must be members of the frozen census.
	for _, id := range []string{
		feature.PlaneSecretGuardExecution.PlaneID(),
		feature.PlaneLocalTurnHandlers.PlaneID(),
		feature.PlaneTerminalDecisionProvider.PlaneID(),
		feature.PlaneControlToolProvider.PlaneID(),
	} {
		_, ok := seen[id]
		require.True(t, ok, "required plane %s missing from StandardPlanes", id)
	}
	require.Equal(t, "secret_guard_execution", feature.PlaneSecretGuardExecution.PlaneID())
	require.Equal(t, "local_turn_handlers", feature.PlaneLocalTurnHandlers.PlaneID())
	require.Equal(t, "terminal_decision_provider", feature.PlaneTerminalDecisionProvider.PlaneID())
	require.Equal(t, "control_tool_provider", feature.PlaneControlToolProvider.PlaneID())
}

// Named planes retain their source rules and frozen occupants.
func TestStandardPlanes_NamedPlanesOccupiedSemantics(t *testing.T) {
	t.Parallel()

	// SecretGuardExecution is binder-only: no feature/host source may supply
	// execution posture, so an occupied value always means the standard
	// distribution composed engine posture for the generation.
	require.Equal(t, feature.MultExclusive, feature.PlaneSecretGuardExecution.Multiplicity)
	require.Equal(t, feature.CombUnsupported, feature.PlaneSecretGuardExecution.Rules.Feature)
	require.Equal(t, feature.CombUnsupported, feature.PlaneSecretGuardExecution.Rules.Host)
	require.Equal(t, feature.CombExclusive, feature.PlaneSecretGuardExecution.Rules.GenerationBinder)

	require.Equal(t, feature.MultOrdered, feature.PlaneLocalTurnHandlers.Multiplicity)
	require.Equal(t, feature.CombConcatenate, feature.PlaneLocalTurnHandlers.Rules.Feature)

	require.Equal(t, feature.MultExclusive, feature.PlaneTerminalDecisionProvider.Multiplicity)
	require.Equal(t, feature.CombExclusive, feature.PlaneTerminalDecisionProvider.Rules.Feature)
	require.Equal(t, feature.ErrTerminalDecisionProviderConflict,
		feature.PlaneTerminalDecisionProvider.ExclusiveConflictError)

	// Unoccupied generation: all three signals read empty.
	emptyFrozen := feature.NewContributionSet().Freeze()
	require.Nil(t, feature.Get(emptyFrozen, feature.PlaneSecretGuardExecution))
	require.Empty(t, feature.Get(emptyFrozen, feature.PlaneLocalTurnHandlers))
	require.True(t, feature.Get(emptyFrozen, feature.PlaneTerminalDecisionProvider) == nil)

	// Occupied generation: each signal reads back the composed occupant.
	occupied := feature.NewContributionSet()
	require.NoError(t, feature.ContributeSource(occupied, feature.PlaneSecretGuardExecution,
		feature.SourceGenerationBinder, "secret-guard-execution",
		&secretguard.ExecutionConfig{AccessMode: "single_user", ConfigVersion: "v1"}))
	require.NoError(t, feature.Contribute(occupied, feature.PlaneLocalTurnHandlers,
		"plugin-local-turn", []localturn.Handler{freezeTestLocalTurnHandler{id: "lt-1", ord: 10}}))
	require.NoError(t, feature.Contribute(occupied, feature.PlaneTerminalDecisionProvider,
		"plugin-terminal", terminaldecision.Provider(dummyTerminalProvider{id: "term-1"})))
	frozen := occupied.Freeze()

	execCfg := feature.Get(frozen, feature.PlaneSecretGuardExecution)
	require.NotNil(t, execCfg, "occupied secret_guard_execution must read back")
	assert.Equal(t, "single_user", execCfg.AccessMode)

	handlers := feature.Get(frozen, feature.PlaneLocalTurnHandlers)
	require.Len(t, handlers, 1, "occupied local_turn_handlers must read back")
	assert.Equal(t, "lt-1", handlers[0].ID())

	provider := feature.Get(frozen, feature.PlaneTerminalDecisionProvider)
	require.NotNil(t, provider, "occupied terminal_decision_provider must read back")
	providerID, hasID := feature.FrozenIdentity(frozen, feature.PlaneTerminalDecisionProvider)
	require.True(t, hasID, "occupied terminal provider must carry a frozen identity")
	assert.Equal(t, "term-1", providerID)
}

// Hook projection is independent of the other typed planes.
func TestStandardPlanes_HookBusInventorySeparate(t *testing.T) {
	t.Parallel()

	// Exactly the four canonical hook planes project into HookConfig; no other
	// standard plane carries a HookTarget annotation.
	hookPlaneIDs := map[string]feature.HookTarget{}
	for _, decl := range feature.StandardPlanes {
		if target := feature.DeclaredHookTargetForTest(decl); target != "" {
			hookPlaneIDs[decl.PlaneID()] = target
		}
	}
	require.Equal(t, map[string]feature.HookTarget{
		"submit_hooks":        feature.HookTargetSubmitHooks,
		"request_part_hooks":  feature.HookTargetRequestPartHooks,
		"response_part_hooks": feature.HookTargetResponsePartHooks,
		"tool_reactors":       feature.HookTargetToolReactors,
	}, hookPlaneIDs, "hook-plane projection must stay exactly four chains")

	// Occupied chains project 1:1 through the generated HookConfig into the
	// core hook bus: submit Handle(*Call) can reject/mutate pre-route,
	// RequestPartHook HandleRequestParts(*Call) mutates request parts, and
	// ToolReactor HandleToolEvent rewrites tool lifecycle events, while
	// ResponsePartHook HandleEvent(*Event) touches response events only.
	cs := feature.NewContributionSet()
	require.NoError(t, feature.Contribute(cs, feature.PlaneSubmitHooks,
		"plugin-hooks", []hooks.SubmitHook{dummySubmitHook{id: "sh-1", ord: 10}}))
	require.NoError(t, feature.Contribute(cs, feature.PlaneRequestPartHooks,
		"plugin-hooks", []hooks.RequestPartHook{dummyRequestPartHook{id: "rqh-1", ord: 20}}))
	require.NoError(t, feature.Contribute(cs, feature.PlaneResponsePartHooks,
		"plugin-hooks", []hooks.ResponsePartHook{dummyResponsePartHook{id: "rsh-1", ord: 30}}))
	require.NoError(t, feature.Contribute(cs, feature.PlaneToolReactors,
		"plugin-hooks", []hooks.ToolReactor{dummyToolReactor{id: "tr-1", ord: 40}}))
	cfg := feature.ProjectHookConfig(cs.Freeze(), hooks.ToolReactorErrorsFailClosed)
	require.Len(t, cfg.SubmitHooks, 1)
	require.Len(t, cfg.RequestPartHooks, 1)
	require.Len(t, cfg.ResponsePartHooks, 1)
	require.Len(t, cfg.ToolReactors, 1)

	bus := corehooks.New(cfg)
	submit, requestParts, responseParts, tools := bus.HookChainLengths()
	require.Equal(t, 1, submit, "bus submit chain must carry the occupied submit hook")
	require.Equal(t, 1, requestParts, "bus request-part chain must carry the occupied request hook")
	require.Equal(t, 1, responseParts, "bus response-part chain must carry the occupied response hook")
	require.Equal(t, 1, tools, "bus tool chain must carry the occupied tool reactor")
}

// TestStandardPlanes_GeneratedManifestParity pins manifest/generated parity
// for the census: every StandardPlanes entry must have exactly one canonical
// generated policy and one generated access binding. Generator currency
// itself (-check) is enforced by TestGenerator_DeterministicTwoRunsByteIdentical
// in this same package.
func TestStandardPlanes_GeneratedManifestParity(t *testing.T) {
	t.Parallel()

	repoRoot := findRepoRoot(t)
	genBytes, err := os.ReadFile(filepath.Join(repoRoot, "pkg", "aipsdk", "feature", "plane_generated.go"))
	require.NoError(t, err)
	gen := string(genBytes)

	require.Contains(t, gen, "Code generated by scripts/generate-feature-planes.go. DO NOT EDIT.")
	require.Equal(t, len(feature.StandardPlanes), strings.Count(gen, "= &generatedPolicy["),
		"generated policy bindings must match StandardPlanes cardinality")
	require.Equal(t, len(feature.StandardPlanes), strings.Count(gen, "= generatedAccess["),
		"generated access bindings must match StandardPlanes cardinality")
}
