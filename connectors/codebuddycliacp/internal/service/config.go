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
	Executable       string  `yaml:"executable"`
	Model            string  `yaml:"model"`
	DefaultWorkspace string  `yaml:"default_workspace"`
	IdleTimeoutS     float64 `yaml:"idle_timeout_seconds"`
	StaleKillDelayS  float64 `yaml:"stale_kill_delay_seconds"`
	AutoAccept       bool    `yaml:"auto_accept"`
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
// The runtime-pool timers are converted through acp.TimerDuration, which
// rejects a value a time.Duration cannot carry: the pool reads a non-positive
// timer as disabled, so an unrepresentable bound must fail the configuration
// rather than silently become no bound at all.
func (c Config) toProduct() (product.Config, error) {
	idleTimeout, err := acp.TimerDuration("idle_timeout_seconds", c.IdleTimeoutS)
	if err != nil {
		return product.Config{}, fmt.Errorf("codebuddycliacp: %w", err)
	}
	staleKillDelay, err := acp.TimerDuration("stale_kill_delay_seconds", c.StaleKillDelayS)
	if err != nil {
		return product.Config{}, fmt.Errorf("codebuddycliacp: %w", err)
	}
	return product.Config{
		ConnectorConfig: acp.ConnectorConfig{
			Executable:       strings.TrimSpace(c.Executable),
			Model:            strings.TrimSpace(c.Model),
			DefaultWorkspace: strings.TrimSpace(c.DefaultWorkspace),
			IdleTimeout:      idleTimeout,
			StaleKillDelay:   staleKillDelay,
		},
		AutoAccept: c.AutoAccept,
	}, nil
}
