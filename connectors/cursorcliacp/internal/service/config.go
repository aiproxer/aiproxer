package service

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/cursorcliacp/internal/product"
	"gopkg.in/yaml.v3"
)

const FactoryKind = "cursorcliacp"

type Config struct {
	Executable        string   `yaml:"executable"`
	Model             string   `yaml:"model"`
	ExtraArgs         []string `yaml:"extra_args"`
	DefaultWorkspace  string   `yaml:"default_workspace"`
	acp.PoolSettings  `yaml:",inline"`
	AutoAccept        bool   `yaml:"auto_accept"`
	TrustWorkspace    bool   `yaml:"trust_workspace"`
	CursorAPIEndpoint string `yaml:"cursor_api_endpoint"`
}

func ParseConfigYAML(raw []byte) (Config, error) {
	cfg := Config{AutoAccept: true}
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("cursorcliacp: config yaml: %w", err)
		}
	}
	return cfg, nil
}

// toProduct resolves the operator configuration into the product configuration.
// The shared pool settings are converted through acp.PoolSettings.Resolve,
// which rejects a value a time.Duration cannot carry rather than silently
// turning it into no bound at all.
func (c Config) toProduct() (product.Config, error) {
	pc := product.Config{
		ConnectorConfig: acp.ConnectorConfig{
			Executable:       strings.TrimSpace(c.Executable),
			Model:            strings.TrimSpace(c.Model),
			ExtraArgs:        c.ExtraArgs,
			DefaultWorkspace: strings.TrimSpace(c.DefaultWorkspace),
		},
		AutoAccept:        c.AutoAccept,
		TrustWorkspace:    c.TrustWorkspace,
		CursorAPIEndpoint: strings.TrimSpace(c.CursorAPIEndpoint),
	}
	if err := c.Resolve(&pc.ConnectorConfig); err != nil {
		return product.Config{}, fmt.Errorf("cursorcliacp: %w", err)
	}
	return pc, nil
}
