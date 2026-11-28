package standardplugins

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/featurebundle"
	"github.com/aiproxer/aiproxer/internal/plugins/features/editprecision"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/stretchr/testify/require"
)

// editPrecisionConfiguredRow is a complete operator configuration: a global
// target, a per-rule override, and one supported backend/model pair.
const editPrecisionConfiguredRow = `
target_temperature: 0.35
max_recent_items: 4
max_scan_bytes_per_result: 2048
max_total_scan_bytes: 4096
model_rules:
  - backend_id: openai-responses
    model_pattern: "^logical-model$"
    temperature_support: supported
    temperature: 0.15
`

// editPrecisionFailureCall carries one fresh failed file-edit tool result, the
// only input that can trigger the feature.
func editPrecisionFailureCall() aipapi.Call {
	return aipapi.Call{Messages: []aipapi.Message{
		{
			Role: aipapi.RoleAssistant,
			Parts: []aipapi.Part{{
				Kind:       aipapi.PartJSON,
				ToolCallID: "call-1",
				ToolName:   "apply_patch",
				Content:    []byte(`{"input":"x"}`),
			}},
		},
		{
			Role: aipapi.RoleTool,
			Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: "call-1",
				ToolName:   "apply_patch",
				Text:       "apply_patch verification failed: Failed to find expected lines in src/main.go",
			}},
		},
	}}
}

// editPrecisionQuietCall carries the same trajectory without a failure.
func editPrecisionQuietCall() aipapi.Call {
	call := editPrecisionFailureCall()
	call.Messages[1].Parts[0].Text = "patch applied"
	return call
}

func editPrecisionMeta(backendID, model string) request.AttemptMeta {
	return request.AttemptMeta{
		TraceID:      "trace-1",
		ALegID:       "aleg-1",
		CandidateKey: "candidate-1",
		BackendID:    backendID,
		Model:        model,
	}
}

// TestStandardBundle_EditPrecisionOptIn proves the standard composition path
// keeps the feature opt-in: an absent or disabled row builds nothing and
// contributes no attempt transform, an enabled row builds exactly one, and an
// invalid configuration fails generation compilation under the feature's name.
func TestStandardBundle_EditPrecisionOptIn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		present, enabled bool
		config           string
		invalid          bool
	}{
		{name: "absent row"},
		{name: "disabled row", present: true},
		{name: "enabled without a config subtree", present: true, enabled: true},
		{name: "enabled with an empty config", present: true, enabled: true, config: "{}\n"},
		{name: "enabled with a null config", present: true, enabled: true, config: "null\n"},
		{name: "enabled with a configured row", present: true, enabled: true, config: editPrecisionConfiguredRow},
		{name: "enabled with an unknown config key", present: true, enabled: true, config: "enabled: true\n", invalid: true},
		{
			name: "enabled with a supported Codex rule", present: true, enabled: true, invalid: true,
			config: "model_rules:\n  - backend_id: openai-codex\n    model_pattern: \"^model$\"\n    temperature_support: supported\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rows []aipsdk.Registration
			if tc.present {
				rows = []aipsdk.Registration{{
					ID:      editprecision.ID,
					Kind:    aipsdk.PluginKindFeature,
					Enabled: tc.enabled,
					Config:  aipsdk.ConfigPayload{Node: featureConfigNode(t, tc.config)},
				}}
			}
			counter := &countingFeatureRegistry{inner: testRegistryWithStdBundle(t)}
			merged, err := featurebundle.MergeFeatureSurfacesWithHost(counter, rows, featurebundle.HostContributions{})

			wantBuilt := 0
			if tc.present && tc.enabled {
				wantBuilt = 1
			}
			require.Equal(t, wantBuilt, counter.calls, "absent/disabled rows must not build the feature")
			if tc.invalid {
				require.ErrorContains(t, err, editprecision.ID)
				require.True(t, merged.Frozen.IsZero())
				return
			}
			require.NoError(t, err)
			transforms := aipfeature.Get(merged.Frozen, aipfeature.PlaneAttemptTransforms)
			require.Len(t, transforms, wantBuilt)
			for _, transform := range transforms {
				require.Equal(t, editprecision.ID, transform.ID())
				require.IsType(t, &editprecision.AttemptTransform{}, transform)
			}
			if wantBuilt == 0 {
				require.Empty(t, occupiedStandardPlanes(t, merged.Frozen))
			} else {
				require.Equal(t, []string{aipfeature.PlaneAttemptTransforms.ID}, occupiedStandardPlanes(t, merged.Frozen))
			}
			require.Empty(t, merged.Lifecycles)
		})
	}
}

// TestStandardBundleRegistersEditPrecisionFactory pins the standard feature
// registration itself: the canonical plugins.features id resolves to a factory
// through the generic registry and contributes one attempt transform.
func TestStandardBundleRegistersEditPrecisionFactory(t *testing.T) {
	t.Parallel()

	bundle, err := standardFeatureFactory(t, editprecision.ID)(featureConfigNode(t, ""))
	require.NoError(t, err)
	require.NoError(t, bundle.Validate())
	require.Len(t, aipfeature.Get(bundle.PlaneSet, aipfeature.PlaneAttemptTransforms), 1)
}

// TestStandardBundle_EditPrecisionConfiguredRowReachesTheTransform proves the
// decoded operator subtree reaches the transform the standard composition path
// produces, and that the per-candidate guards hold at that seam.
func TestStandardBundle_EditPrecisionConfiguredRowReachesTheTransform(t *testing.T) {
	t.Parallel()

	reg := testRegistryWithStdBundle(t)
	merged, err := featurebundle.MergeFeatureSurfacesWithHost(reg, []aipsdk.Registration{{
		ID:      editprecision.ID,
		Kind:    aipsdk.PluginKindFeature,
		Enabled: true,
		Config:  aipsdk.ConfigPayload{Node: featureConfigNode(t, editPrecisionConfiguredRow)},
	}}, featurebundle.HostContributions{})
	require.NoError(t, err)
	transforms := aipfeature.Get(merged.Frozen, aipfeature.PlaneAttemptTransforms)
	require.Len(t, transforms, 1)
	transform := transforms[0]

	t.Run("supported candidate receives the rule temperature", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionFailureCall()
		decision, err := transform.HandleAttempt(context.Background(), &call,
			editPrecisionMeta("openai-responses", "logical-model"), request.Services{})
		require.NoError(t, err)
		require.Equal(t, request.AttemptContinue, decision.Kind)
		require.NotNil(t, call.Options.Temperature)
		require.InDelta(t, 0.15, *call.Options.Temperature, 1e-9)
	})

	t.Run("unlisted backend is untouched", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionFailureCall()
		_, err := transform.HandleAttempt(context.Background(), &call,
			editPrecisionMeta("my-compatible-backend", "logical-model"), request.Services{})
		require.NoError(t, err)
		require.Nil(t, call.Options.Temperature)
	})

	t.Run("Codex route is untouched", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionFailureCall()
		_, err := transform.HandleAttempt(context.Background(), &call,
			editPrecisionMeta("openai-codex", "logical-model"), request.Services{})
		require.NoError(t, err)
		require.Nil(t, call.Options.Temperature)
	})

	t.Run("quiet request is untouched", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionQuietCall()
		_, err := transform.HandleAttempt(context.Background(), &call,
			editPrecisionMeta("openai-responses", "logical-model"), request.Services{})
		require.NoError(t, err)
		require.Nil(t, call.Options.Temperature)
	})
}
