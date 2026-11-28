package service

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/agycliacp/internal/product"
	"gopkg.in/yaml.v3"
)

const FactoryKind = "agycliacp"

type Config struct {
	Executable          string   `yaml:"executable"`
	Model               string   `yaml:"model"`
	ExtraArgs           []string `yaml:"extra_args"`
	DefaultWorkspace    string   `yaml:"default_workspace"`
	IdleTimeoutS        float64  `yaml:"idle_timeout_seconds"`
	StaleKillDelayS     float64  `yaml:"stale_kill_delay_seconds"`
	WrapperExecutable   string   `yaml:"wrapper_executable"`
	WrapperAutoDownload *bool    `yaml:"wrapper_auto_download"`
	WrapperCacheDir     string   `yaml:"wrapper_cache_dir"`
	AGYBinary           string   `yaml:"agy_binary"`
	SkipPermissions     *bool    `yaml:"skip_permissions"`
	TimeoutSeconds      int      `yaml:"timeout_seconds"`
}

func ParseConfigYAML(raw []byte) (Config, error) {
	var cfg Config
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("agycliacp: config yaml: %w", err)
		}
	}
	return cfg, nil
}

// toProduct resolves the operator configuration into the product configuration.
// The pool timers are converted through acp.TimerDuration, which rejects a
// value whose duration does not fit: the runtime pool reads a non-positive
// timer as disabled, so an unrepresentable bound must fail the configuration
// instead of silently disabling it.
func (c Config) toProduct() (product.Config, error) {
	idleTimeout, err := acp.TimerDuration("idle_timeout_seconds", c.IdleTimeoutS)
	if err != nil {
		return product.Config{}, fmt.Errorf("agycliacp: %w", err)
	}
	staleKillDelay, err := acp.TimerDuration("stale_kill_delay_seconds", c.StaleKillDelayS)
	if err != nil {
		return product.Config{}, fmt.Errorf("agycliacp: %w", err)
	}
	pc := product.Config{
		ConnectorConfig: acp.ConnectorConfig{
			Executable: strings.TrimSpace(c.Executable), Model: strings.TrimSpace(c.Model),
			ExtraArgs: c.ExtraArgs, DefaultWorkspace: strings.TrimSpace(c.DefaultWorkspace),
		},
		WrapperExecutable:   strings.TrimSpace(c.WrapperExecutable),
		WrapperAutoDownload: true,
		WrapperCacheDir:     strings.TrimSpace(c.WrapperCacheDir),
		AGYBinary:           strings.TrimSpace(c.AGYBinary),
		TimeoutSeconds:      c.TimeoutSeconds,
		SkipPermissions:     true,
	}
	pc.IdleTimeout = idleTimeout
	pc.StaleKillDelay = staleKillDelay
	if pc.TimeoutSeconds <= 0 {
		pc.TimeoutSeconds = product.DefaultTimeoutSeconds
	}
	if c.WrapperAutoDownload != nil {
		pc.WrapperAutoDownload = *c.WrapperAutoDownload
	}
	if c.SkipPermissions != nil {
		pc.SkipPermissions = *c.SkipPermissions
	}
	return pc, nil
}
