package service

import (
	"testing"
	"time"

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
	cfg, err := ParseConfigYAML([]byte("idle_timeout_seconds: 1.5\nstale_kill_delay_seconds: 0.2\n"))
	if err != nil {
		t.Fatalf("representable timers rejected: %v", err)
	}
	pc := mustProduct(t, cfg)
	if pc.IdleTimeout != 1500*time.Millisecond || pc.StaleKillDelay != 200*time.Millisecond {
		t.Fatalf("timers = %v/%v, want 1.5s/0.2s", pc.IdleTimeout, pc.StaleKillDelay)
	}
}

// TestConfigRejectsUnrepresentableTimerSeconds pins that a seconds value a
// time.Duration cannot carry fails the configuration. Converting it narrows
// to a non-positive duration, and the runtime pool reads that as
// disabled, so a misconfigured bound would silently become no bound at all.
func TestConfigRejectsUnrepresentableTimerSeconds(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"idle_timeout_seconds", "stale_kill_delay_seconds"} {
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
