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
	IdleTimeoutS      float64  `yaml:"idle_timeout_seconds"`
	StaleKillDelayS   float64  `yaml:"stale_kill_delay_seconds"`
	AutoAccept        bool     `yaml:"auto_accept"`
	TrustWorkspace    bool     `yaml:"trust_workspace"`
	CursorAPIEndpoint string   `yaml:"cursor_api_endpoint"`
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
// The runtime-pool timers are converted through acp.TimerDuration, which
// rejects a value a time.Duration cannot carry: the pool reads a non-positive
// timer as disabled, so an unrepresentable bound must fail the configuration
// rather than silently become no bound at all.
func (c Config) toProduct() (product.Config, error) {
	idleTimeout, err := acp.TimerDuration("idle_timeout_seconds", c.IdleTimeoutS)
	if err != nil {
		return product.Config{}, fmt.Errorf("cursorcliacp: %w", err)
	}
	staleKillDelay, err := acp.TimerDuration("stale_kill_delay_seconds", c.StaleKillDelayS)
	if err != nil {
		return product.Config{}, fmt.Errorf("cursorcliacp: %w", err)
	}
	return product.Config{
		ConnectorConfig: acp.ConnectorConfig{
			Executable:       strings.TrimSpace(c.Executable),
			Model:            strings.TrimSpace(c.Model),
			ExtraArgs:        c.ExtraArgs,
			DefaultWorkspace: strings.TrimSpace(c.DefaultWorkspace),
			IdleTimeout:      idleTimeout,
			StaleKillDelay:   staleKillDelay,
		},
		AutoAccept:        c.AutoAccept,
		TrustWorkspace:    c.TrustWorkspace,
		CursorAPIEndpoint: strings.TrimSpace(c.CursorAPIEndpoint),
	}, nil
}
