package acp

import (
	"fmt"
	"time"
)

// PoolSettings is the shared operator-facing pool configuration of the ACP
// CLI subprocess connectors. Connector service configs embed it (with
// `yaml:",inline"`) so the YAML keys, timer conversion, and validation live
// in exactly one place instead of being copied per connector.
//
// Zero-value semantics per field:
//   - IdleTimeoutS: zero or negative disables idle reaping.
//   - StaleKillDelayS: nil (key absent) leaves stale-kill derivation to
//     [BoundedPoolConfig] (idle timeout, else 5 minutes); a pointer to a
//     non-positive value explicitly disables stale kills; a pointer to a
//     positive value is the delay. It is a pointer because unset and an
//     explicit zero must stay distinguishable, which a plain float64
//     cannot express.
//   - MaxRuntimes: zero selects the [BoundedPoolConfig] default bound; a
//     negative value is rejected by [PoolSettings.Resolve].
//   - ClaimWaitS: zero or negative selects the [BoundedPoolConfig] default
//     claim wait.
type PoolSettings struct {
	IdleTimeoutS    float64  `yaml:"idle_timeout_seconds"`
	StaleKillDelayS *float64 `yaml:"stale_kill_delay_seconds"`
	MaxRuntimes     int      `yaml:"max_runtimes"`
	ClaimWaitS      float64  `yaml:"claim_wait_seconds"`
}

// Resolve converts the operator seconds values into dst through
// [TimerDuration], which rejects a value a time.Duration cannot carry.
// An unrepresentable bound must fail the configuration rather than
// silently become no bound at all. On error dst is left unchanged.
func (s PoolSettings) Resolve(dst *ConnectorConfig) error {
	if dst == nil {
		return fmt.Errorf("acp: pool settings require a non-nil ConnectorConfig")
	}
	idleTimeout, err := TimerDuration("idle_timeout_seconds", s.IdleTimeoutS)
	if err != nil {
		return err
	}
	var staleKillDelay time.Duration
	staleKillDisabled := false
	if s.StaleKillDelayS != nil {
		staleKillDelay, err = TimerDuration("stale_kill_delay_seconds", *s.StaleKillDelayS)
		if err != nil {
			return err
		}
		if staleKillDelay == 0 {
			staleKillDisabled = true
		}
	}
	claimWait, err := TimerDuration("claim_wait_seconds", s.ClaimWaitS)
	if err != nil {
		return err
	}
	if s.MaxRuntimes < 0 {
		return fmt.Errorf("max_runtimes must not be negative")
	}
	dst.IdleTimeout = idleTimeout
	dst.StaleKillDelay = staleKillDelay
	dst.StaleKillDisabled = staleKillDisabled
	dst.MaxRuntimes = s.MaxRuntimes
	dst.ClaimWait = claimWait
	return nil
}
