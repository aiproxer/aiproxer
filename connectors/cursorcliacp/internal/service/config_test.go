package service

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/cursorcliacp/internal/product"
)

// mustProduct resolves the parsed configuration, failing the test when the
// resolution rejects it.
func mustProduct(tb testing.TB, cfg Config) product.Config {
	tb.Helper()
	pc, err := cfg.toProduct()
	if err != nil {
		tb.Fatalf("toProduct: %v", err)
	}
	return pc
}

// TestConfigKeepsRepresentableTimerSeconds pins that representable ACP pool
// timers reach the product configuration unchanged.
func TestConfigKeepsRepresentableTimerSeconds(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte("idle_timeout_seconds: 1.5\nstale_kill_delay_seconds: 0.2\nmax_runtimes: 7\nclaim_wait_seconds: 2.5\n"))
	if err != nil {
		t.Fatalf("representable timers rejected: %v", err)
	}
	pc := mustProduct(t, cfg)
	if pc.IdleTimeout != 1500*time.Millisecond || pc.StaleKillDelay != 200*time.Millisecond {
		t.Fatalf("timers = %v/%v, want 1.5s/0.2s", pc.IdleTimeout, pc.StaleKillDelay)
	}
	if pc.MaxRuntimes != 7 || pc.ClaimWait != 2500*time.Millisecond {
		t.Fatalf("pool bounds = %d/%v, want 7/2.5s", pc.MaxRuntimes, pc.ClaimWait)
	}
}

// TestConfigExplicitZeroStaleKillDisablesStaleKill pins that an operator
// who explicitly sets stale_kill_delay_seconds: 0 disables stale kills,
// matching the pre-bounded-pool contract where a zero StaleKillDelay in
// RuntimePoolConfig disables the stale-kill timer. An unset value keeps the
// bounded-pool derivation (idle timeout, else the 5m default).
func TestConfigExplicitZeroStaleKillDisablesStaleKill(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte("idle_timeout_seconds: 45\nstale_kill_delay_seconds: 0\n"))
	if err != nil {
		t.Fatalf("explicit zero stale kill rejected: %v", err)
	}
	pc := mustProduct(t, cfg)
	if got := acp.BoundedPoolConfig(pc.ConnectorConfig).StaleKillDelay; got != 0 {
		t.Fatalf("explicit zero stale kill resolved to %v, want stale kills disabled (0)", got)
	}

	cfg, err = ParseConfigYAML([]byte("idle_timeout_seconds: 45\n"))
	if err != nil {
		t.Fatalf("unset stale kill rejected: %v", err)
	}
	pc = mustProduct(t, cfg)
	if got := acp.BoundedPoolConfig(pc.ConnectorConfig).StaleKillDelay; got != 45*time.Second {
		t.Fatalf("unset stale kill resolved to %v, want idle fallback 45s", got)
	}
}

// TestConfigRejectsUnrepresentableTimerSeconds pins that a seconds value a
// time.Duration cannot carry fails the configuration. Converting it narrows
// to a non-positive duration, and the runtime pool reads that as
// disabled, so a misconfigured bound would silently become no bound at all.
func TestConfigRejectsUnrepresentableTimerSeconds(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"idle_timeout_seconds", "stale_kill_delay_seconds", "claim_wait_seconds"} {
		for _, value := range []string{"1e10", "1e-10", ".inf", "-.inf", ".nan"} {
			cfg, err := ParseConfigYAML([]byte(field + ": " + value + "\n"))
			if err != nil {
				continue
			}
			if _, err := cfg.toProduct(); err == nil {
				t.Fatalf("%s: %s must fail closed", field, value)
			}
		}
	}
}
