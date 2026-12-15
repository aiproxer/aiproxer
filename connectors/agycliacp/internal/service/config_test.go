package service

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connectors/agycliacp/internal/product"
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

func TestConfigWrapperAutoDownloadDefaultsOnAndCanBeDisabled(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !mustProduct(t, cfg).WrapperAutoDownload {
		t.Fatal("wrapper auto-download should default to enabled")
	}

	cfg, err = ParseConfigYAML([]byte("wrapper_auto_download: false\nwrapper_cache_dir: /tmp/wrappers\n"))
	if err != nil {
		t.Fatal(err)
	}
	productCfg := mustProduct(t, cfg)
	if productCfg.WrapperAutoDownload {
		t.Fatal("wrapper auto-download opt-out was ignored")
	}
	if productCfg.WrapperCacheDir != "/tmp/wrappers" {
		t.Fatalf("cache dir = %q", productCfg.WrapperCacheDir)
	}
}

func TestConfigDefaultTimeoutIsFourHours(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := mustProduct(t, cfg).TimeoutSeconds
	if got != product.DefaultTimeoutSeconds {
		t.Fatalf("timeout seconds = %d, want %d", got, product.DefaultTimeoutSeconds)
	}
	if product.DefaultTimeoutSeconds != 4*60*60 {
		t.Fatalf("expected four-hour default, got %d", product.DefaultTimeoutSeconds)
	}
}

func TestConfigExplicitTimeoutIsPreserved(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte("timeout_seconds: 30\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustProduct(t, cfg).TimeoutSeconds; got != 30 {
		t.Fatalf("timeout seconds = %d, want 30", got)
	}
}

// TestConfigKeepsRepresentableTimerSeconds pins that representable pool timers
// reach the product configuration unchanged.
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
