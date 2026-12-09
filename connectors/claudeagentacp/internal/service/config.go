package service

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/claudeagentacp/internal/product"
)

// The documented runtime limits. A turn waits for the previous turn of the
// same conversation to release its runtime, and the pool keeps a bounded
// number of live agent processes. Both are operator-configurable.
const (
	// DefaultTurnWaitSeconds bounds how long a turn waits for the previous
	// turn of the same conversation to release its runtime.
	DefaultTurnWaitSeconds = 30
	// DefaultMaxRuntimes bounds the live agent processes of one instance.
	DefaultMaxRuntimes = 8
	// MaxRuntimesLimit is the largest accepted runtime bound.
	MaxRuntimesLimit = 64
)

// Config deliberately has no credential or arbitrary SDK/argv fields.
type Config struct {
	Executable         string                `yaml:"executable"`
	DefaultWorkspace   string                `yaml:"default_workspace"`
	CredentialSource   string                `yaml:"credential_source"`
	AdminPolicy        string                `yaml:"admin_policy"`
	PermissionPolicy   string                `yaml:"permission_policy"`
	EnvAllowlist       []string              `yaml:"env_allowlist"`
	IdleTimeoutSeconds float64               `yaml:"idle_timeout_seconds"`
	TurnWaitSeconds    float64               `yaml:"turn_wait_seconds"`
	MaxRuntimes        int                   `yaml:"max_runtimes"`
	Gateway            product.GatewayConfig `yaml:"gateway"`

	// idleTimeout and claimWait are resolved by ParseConfigYAML through
	// acp.TimerDuration, the single boundary that converts operator seconds
	// into durations and rejects a value a time.Duration cannot carry. They are
	// derived state, not YAML fields.
	idleTimeout time.Duration
	claimWait   time.Duration
}

// ParseConfigYAML parses the operator configuration. The defaults are the
// documented ones: a turn waits for the previous turn of the same
// conversation to release its runtime, and the pool keeps a bounded number of
// live agent processes.
func ParseConfigYAML(raw []byte) (Config, error) {
	cfg := Config{CredentialSource: "api_key", AdminPolicy: "refuse", PermissionPolicy: "bypass", TurnWaitSeconds: DefaultTurnWaitSeconds, MaxRuntimes: DefaultMaxRuntimes}
	invalid := errors.New("claudeagentacp: invalid configuration; use typed non-secret fields and opaque Configure secrets")
	if len(raw) > 64<<10 {
		return Config{}, invalid
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		d := yaml.NewDecoder(bytes.NewReader(raw))
		d.KnownFields(true)
		if err := d.Decode(&cfg); err != nil {
			return Config{}, invalid
		}
		var extra any
		if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
			return Config{}, invalid
		}
	}
	// A negative timer is a configuration error here, not the unset state:
	// zero stays the documented "disabled" value. TimerDuration owns the
	// representability bound and rejects non-finite or unrepresentable values.
	if cfg.IdleTimeoutSeconds < 0 || cfg.TurnWaitSeconds < 0 {
		return Config{}, invalid
	}
	idleTimeout, err := acp.TimerDuration("idle_timeout_seconds", cfg.IdleTimeoutSeconds)
	if err != nil {
		return Config{}, invalid
	}
	claimWait, err := acp.TimerDuration("turn_wait_seconds", cfg.TurnWaitSeconds)
	if err != nil {
		return Config{}, invalid
	}
	cfg.idleTimeout, cfg.claimWait = idleTimeout, claimWait
	if cfg.MaxRuntimes < 0 || cfg.MaxRuntimes > MaxRuntimesLimit {
		return Config{}, invalid
	}
	if cfg.CredentialSource == "" {
		cfg.CredentialSource = "api_key"
	}
	if cfg.AdminPolicy == "" {
		cfg.AdminPolicy = "refuse"
	}
	if cfg.PermissionPolicy == "" {
		cfg.PermissionPolicy = "bypass"
	}
	if cfg.PermissionPolicy != "bypass" && cfg.PermissionPolicy != "deny" {
		return Config{}, errors.New("claudeagentacp: permission_policy must be bypass or deny")
	}
	if cfg.AdminPolicy != "refuse" && cfg.AdminPolicy != "honor" {
		return Config{}, errors.New("claudeagentacp: admin_policy must be refuse or honor")
	}
	if cfg.DefaultWorkspace != "" && !filepath.IsAbs(cfg.DefaultWorkspace) {
		return Config{}, errors.New("claudeagentacp: default_workspace must be absolute")
	}
	if cfg.CredentialSource == "gateway" {
		if err := product.ValidateGatewayConfig(cfg.Gateway); err != nil {
			return Config{}, err
		}
	} else if !cfg.Gateway.Empty() {
		return Config{}, errors.New("claudeagentacp: gateway configuration requires credential_source gateway")
	}
	return cfg, nil
}
