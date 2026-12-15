package acp

import (
	"math"
	"testing"
	"time"
)

func secondsPtr(v float64) *float64 { return &v }

// TestPoolSettingsResolve pins the shared YAML-to-ConnectorConfig boundary
// every ACP CLI connector service uses: unset stale kill derives at the
// pool layer, an explicit non-positive stale_kill_delay_seconds disables
// stale kills, representable values land unchanged, and unrepresentable
// timers or a negative bound fail instead of becoming no bound at all.
func TestPoolSettingsResolve(t *testing.T) {
	t.Parallel()
	t.Run("unset stale kill stays unset for derivation", func(t *testing.T) {
		t.Parallel()
		var cfg ConnectorConfig
		if err := (PoolSettings{IdleTimeoutS: 45}).Resolve(&cfg); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if cfg.StaleKillDisabled || cfg.StaleKillDelay != 0 {
			t.Fatalf("stale kill = %v disabled=%v, want unset", cfg.StaleKillDelay, cfg.StaleKillDisabled)
		}
		if got := BoundedPoolConfig(cfg).StaleKillDelay; got != 45*time.Second {
			t.Fatalf("derived stale kill = %v, want idle fallback 45s", got)
		}
	})
	for _, value := range []float64{0, -1} {
		cfg := ConnectorConfig{}
		if err := (PoolSettings{IdleTimeoutS: 45, StaleKillDelayS: secondsPtr(value)}).Resolve(&cfg); err != nil {
			t.Fatalf("Resolve(%v): %v", value, err)
		}
		if !cfg.StaleKillDisabled {
			t.Fatalf("explicit stale %v: StaleKillDisabled = false, want true", value)
		}
		if got := BoundedPoolConfig(cfg).StaleKillDelay; got != 0 {
			t.Fatalf("explicit stale %v: derived stale kill = %v, want disabled (0)", value, got)
		}
	}
	t.Run("representable values land unchanged", func(t *testing.T) {
		t.Parallel()
		var cfg ConnectorConfig
		settings := PoolSettings{IdleTimeoutS: 1.5, StaleKillDelayS: secondsPtr(0.2), MaxRuntimes: 7, ClaimWaitS: 2.5}
		if err := settings.Resolve(&cfg); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if cfg.IdleTimeout != 1500*time.Millisecond || cfg.StaleKillDelay != 200*time.Millisecond || cfg.StaleKillDisabled || cfg.MaxRuntimes != 7 || cfg.ClaimWait != 2500*time.Millisecond {
			t.Fatalf("resolved = %+v", cfg)
		}
	})
	t.Run("negative max runtimes fails closed", func(t *testing.T) {
		t.Parallel()
		var cfg ConnectorConfig
		if err := (PoolSettings{MaxRuntimes: -1}).Resolve(&cfg); err == nil {
			t.Fatal("negative max_runtimes resolved without error")
		}
	})
	t.Run("unrepresentable timers fail closed", func(t *testing.T) {
		t.Parallel()
		cases := []PoolSettings{
			{IdleTimeoutS: 1e10},
			{IdleTimeoutS: math.NaN()},
			{StaleKillDelayS: secondsPtr(1e10)},
			{StaleKillDelayS: secondsPtr(math.Inf(1))},
			{ClaimWaitS: 1e10},
			{ClaimWaitS: 1e-10},
			{ClaimWaitS: math.NaN()},
		}
		for _, settings := range cases {
			var cfg ConnectorConfig
			if err := settings.Resolve(&cfg); err == nil {
				t.Fatalf("settings %+v resolved without error", settings)
			}
		}
	})
	t.Run("nil destination fails", func(t *testing.T) {
		t.Parallel()
		if err := (PoolSettings{}).Resolve(nil); err == nil {
			t.Fatal("nil destination resolved without error")
		}
	})
}
