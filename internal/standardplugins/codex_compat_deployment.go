package standardplugins

import (
	"errors"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/plugins/features/codexclientcompat"
)

// ValidateCodexCompatDeployment rejects an enabled codex-client-compat feature
// when an enabled openai-chatgpt-plan backend claims the openai-codex instance
// id, because the feature targets that instance id regardless of factory kind.
func ValidateCodexCompatDeployment(cfg *config.Config) error {
	hookEnabled := slices.ContainsFunc(cfg.Plugins.Features, func(row config.PluginConfig) bool {
		return row.Enabled && row.FactoryID() == codexclientcompat.ID
	})
	if !hookEnabled {
		return nil
	}
	for _, row := range cfg.Plugins.Backends {
		if row.Enabled && row.InstanceID() == "openai-codex" && row.FactoryID() == "openai-chatgpt-plan" {
			return errors.New(`codex-client-compat targets the instance "openai-codex"; rename the openai-chatgpt-plan instance or disable the feature`)
		}
	}
	return nil
}
