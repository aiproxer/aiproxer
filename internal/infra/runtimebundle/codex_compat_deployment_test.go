package runtimebundle

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/stretchr/testify/require"
)

func TestCodexCompatDeploymentRejectsSIWCInstanceCollision(t *testing.T) {
	for _, tc := range []struct {
		name, kind, instance string
		feature, backend     bool
		reject               bool
	}{
		{"collision", "openai-chatgpt-plan", "openai-codex", true, true, true},
		{"renamed SIWC", "openai-chatgpt-plan", "plan", true, true, false},
		{"disabled hook", "openai-chatgpt-plan", "openai-codex", false, true, false},
		{"disabled backend", "openai-chatgpt-plan", "openai-codex", true, false, false},
		{"legacy Codex", "openai-codex", "openai-codex", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Plugins.Backends = []config.PluginConfig{{ID: tc.instance, Kind: tc.kind, Enabled: tc.backend}}
			cfg.Plugins.Features = []config.PluginConfig{{ID: "codex-compat-custom-id", Kind: "codex-client-compat", Enabled: tc.feature}}
			err := extraBootstrapValidate(cfg)
			if tc.reject {
				require.ErrorContains(t, err, "codex-client-compat")
				require.ErrorContains(t, err, "openai-chatgpt-plan")
				return
			}
			require.NoError(t, err)
		})
	}
}
