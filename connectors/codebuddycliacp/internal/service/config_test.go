package service

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/product"
)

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

// TestConfigRejectsUnrepresentableTimerSeconds pins that a seconds value a
// time.Duration cannot carry fails the configuration instead of becoming a
// disabled pool timer.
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

func TestParseConfigYAML_knownFields(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte("executable: /usr/local/bin/codebuddy\nmodel: deepseek-v4.1-flash\ndefault_workspace: /tmp/ws\nauto_accept: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Executable != "/usr/local/bin/codebuddy" || cfg.Model != "deepseek-v4.1-flash" || !cfg.AutoAccept {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestParseConfigYAML_rejectsUnknownFields(t *testing.T) {
	t.Parallel()
	_, err := ParseConfigYAML([]byte("extra_args: [\"--serve\"]\n"))
	if err == nil {
		t.Fatal("unknown field must be rejected")
	}
	if !strings.Contains(err.Error(), "extra_args") {
		t.Fatalf("err = %v", err)
	}
}
