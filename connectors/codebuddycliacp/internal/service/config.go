package service

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/product"
	"gopkg.in/yaml.v3"
)

// FactoryKind is the connector's factory kind and route prefix.
const FactoryKind = "codebuddycliacp"

// Config is the operator-facing configuration for one CodeBuddy instance.
// Unknown fields are rejected so a typo cannot silently disable a setting.
type Config struct {
	Executable       string `yaml:"executable"`
	Model            string `yaml:"model"`
	DefaultWorkspace string `yaml:"default_workspace"`
	acp.PoolSettings `yaml:",inline"`
	AutoAccept       bool `yaml:"auto_accept"`
}

// ParseConfigYAML decodes one instance configuration. Empty input is a valid
// zero configuration; unknown keys are configuration errors.
func ParseConfigYAML(raw []byte) (Config, error) {
	cfg := Config{AutoAccept: true}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("codebuddycliacp: config yaml: %w", err)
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
			DefaultWorkspace: strings.TrimSpace(c.DefaultWorkspace),
		},
		AutoAccept: c.AutoAccept,
	}
	if err := c.Resolve(&pc.ConnectorConfig); err != nil {
		return product.Config{}, fmt.Errorf("codebuddycliacp: %w", err)
	}
	return pc, nil
}
