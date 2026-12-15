package acp

import (
	"testing"
	"time"
)

// TestBoundedPoolConfig pins the shared subprocess-pool bounds and the
// stale-kill derivation (disabled > explicit > idle > 5m default) every
// ACP CLI connector inherits. Claim: no connector built on
// BoundedPoolConfig can regress to an unbounded pool or an accidental
// stale-kill default, and an explicit disable stays disabled.
func TestBoundedPoolConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		cfg       ConnectorConfig
		wantIdle  time.Duration
		wantStale time.Duration
		wantMax   int
		wantClaim time.Duration
	}{
		{name: "explicit stale wins", cfg: ConnectorConfig{IdleTimeout: 30 * time.Second, StaleKillDelay: 90 * time.Second}, wantIdle: 30 * time.Second, wantStale: 90 * time.Second, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "idle fallback", cfg: ConnectorConfig{IdleTimeout: 45 * time.Second}, wantIdle: 45 * time.Second, wantStale: 45 * time.Second, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "negative stale falls back to idle", cfg: ConnectorConfig{IdleTimeout: 90 * time.Second, StaleKillDelay: -time.Second}, wantIdle: 90 * time.Second, wantStale: 90 * time.Second, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "explicit disable wins over idle fallback", cfg: ConnectorConfig{IdleTimeout: 45 * time.Second, StaleKillDisabled: true}, wantIdle: 45 * time.Second, wantStale: 0, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "explicit disable wins over explicit delay", cfg: ConnectorConfig{StaleKillDelay: 90 * time.Second, StaleKillDisabled: true}, wantIdle: 0, wantStale: 0, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "both unset defaults stale to 5m", cfg: ConnectorConfig{}, wantIdle: 0, wantStale: 5 * time.Minute, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "negative values treated as unset", cfg: ConnectorConfig{IdleTimeout: -time.Second, StaleKillDelay: -time.Second}, wantIdle: 0, wantStale: 5 * time.Minute, wantMax: 4, wantClaim: 5 * time.Second},
		{name: "explicit bounds win", cfg: ConnectorConfig{IdleTimeout: 30 * time.Second, StaleKillDelay: 90 * time.Second, MaxRuntimes: 7, ClaimWait: 9 * time.Second}, wantIdle: 30 * time.Second, wantStale: 90 * time.Second, wantMax: 7, wantClaim: 9 * time.Second},
		{name: "negative bounds use defaults", cfg: ConnectorConfig{MaxRuntimes: -2, ClaimWait: -time.Second}, wantIdle: 0, wantStale: 5 * time.Minute, wantMax: 4, wantClaim: 5 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := BoundedPoolConfig(tc.cfg)
			if got.IdleTimeout != tc.wantIdle {
				t.Fatalf("IdleTimeout = %v, want %v", got.IdleTimeout, tc.wantIdle)
			}
			if got.StaleKillDelay != tc.wantStale {
				t.Fatalf("StaleKillDelay = %v, want %v", got.StaleKillDelay, tc.wantStale)
			}
			if got.MaxRuntimes != tc.wantMax {
				t.Fatalf("MaxRuntimes = %d, want %d", got.MaxRuntimes, tc.wantMax)
			}
			if got.ClaimWait != tc.wantClaim {
				t.Fatalf("ClaimWait = %v, want %v", got.ClaimWait, tc.wantClaim)
			}
		})
	}
}
