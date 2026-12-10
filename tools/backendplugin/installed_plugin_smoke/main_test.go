package main

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSmokeConfigurationsUseHostCredentialAuthority(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"minimal": minimalConfigYAML(),
		"plugins": pluginsConfigYAML(t.TempDir(), "stub", "multi", "localstub", "codex", true),
	} {
		t.Run(name, func(t *testing.T) {
			var cfg struct {
				Plugins struct {
					Backends []struct {
						ID     string         `yaml:"id"`
						Config map[string]any `yaml:"config"`
					} `yaml:"backends"`
				} `yaml:"plugins"`
			}
			if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, backend := range cfg.Plugins.Backends {
				if backend.ID != "openai-responses" {
					continue
				}
				found = true
				if len(backend.Config) != 0 {
					t.Fatal("unused built-in backend must use host credential authority, not inline credential configuration")
				}
			}
			if !found {
				t.Fatal("fixture did not exercise the built-in backend")
			}
		})
	}
}
