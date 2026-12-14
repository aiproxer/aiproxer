package config_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func validServerLimitsPlugins() config.PluginsConfig {
	return config.PluginsConfig{
		Backends: []config.PluginConfig{{ID: "b1", Enabled: true}},
	}
}

func TestValidate_serverLimitsDefaultsApplied(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Server:  config.ServerConfig{},
		Plugins: validServerLimitsPlugins(),
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.MaxConcurrentDecodes != 0 {
		t.Fatalf("MaxConcurrentDecodes = %d, want 0 (unstamped; EffectiveMaxConcurrentDecodes applies the core-proportional default)", cfg.Server.MaxConcurrentDecodes)
	}
	if got, want := cfg.Server.EffectiveMaxConcurrentDecodes(), max(32, 4*runtime.GOMAXPROCS(0)); got != want {
		t.Fatalf("EffectiveMaxConcurrentDecodes() = %d, want %d", got, want)
	}
	if cfg.Server.MaxInflightDecodeBytes != config.DefaultMaxInflightDecodeBytes {
		t.Fatalf("MaxInflightDecodeBytes = %d, want %d", cfg.Server.MaxInflightDecodeBytes, config.DefaultMaxInflightDecodeBytes)
	}
	if cfg.Server.MaxPendingWireEvents != 0 {
		t.Fatalf("MaxPendingWireEvents = %d, want 0 (unlimited; no Validate default)", cfg.Server.MaxPendingWireEvents)
	}
}

func TestValidate_serverImplicitBodyLimitFitsDecodeBudget(t *testing.T) {
	t.Parallel()

	const budget = 16 << 20
	cfg := &config.Config{
		Server:  config.ServerConfig{MaxInflightDecodeBytes: budget},
		Plugins: validServerLimitsPlugins(),
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Server.EffectiveMaxRequestBodyBytes(); got != budget {
		t.Fatalf("effective frontend body limit = %d, want %d", got, budget)
	}
	if got := cfg.Server.EffectiveMaxRequestBodyBytesForBudget(); got != budget {
		t.Fatalf("effective budget body limit = %d, want %d", got, budget)
	}
}

func TestValidate_serverInflightDecodeBytesBelowBodyLimitRejected(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Server: config.ServerConfig{
			MaxRequestBodyBytes:    16 << 20,
			MaxInflightDecodeBytes: 8 << 20,
		},
		Plugins: validServerLimitsPlugins(),
	}
	if err := config.Validate(cfg); err == nil {
		t.Fatal("expected error when max_inflight_decode_bytes < max_request_body_bytes")
	}
}

func TestValidate_serverLimitsNegativeRejected(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cfg  config.ServerConfig
	}{
		{"concurrent", config.ServerConfig{MaxConcurrentDecodes: -1}},
		{"inflight", config.ServerConfig{MaxInflightDecodeBytes: -1}},
		{"pending", config.ServerConfig{MaxPendingWireEvents: -1}},
		{"decode_waiters", config.ServerConfig{MaxDecodeWaiters: ptrIntForTest(-1)}},
		{"decode_wait", config.ServerConfig{MaxDecodeWait: "bogus"}},
		{"decode_wait_zero", config.ServerConfig{MaxDecodeWait: "0s"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Server: tc.cfg, Plugins: validServerLimitsPlugins()}
			if err := config.Validate(cfg); err == nil {
				t.Fatal("expected validation error for negative server limit")
			}
		})
	}
}

func TestValidate_serverLimitsExplicitCustomPreserved(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Server: config.ServerConfig{
			MaxConcurrentDecodes:   8,
			MaxInflightDecodeBytes: 16 << 20,
			MaxPendingWireEvents:   64,
			MaxRequestBodyBytes:    8 << 20,
		},
		Plugins: validServerLimitsPlugins(),
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.MaxConcurrentDecodes != 8 || cfg.Server.MaxInflightDecodeBytes != 16<<20 || cfg.Server.MaxPendingWireEvents != 64 {
		t.Fatalf("custom limits mutated: %+v", cfg.Server)
	}
}

func ptrIntForTest(v int) *int { return &v }

// Not parallel: pins process-wide GOMAXPROCS to exercise the formula edges.
func TestServerConfig_effectiveMaxConcurrentDecodesFormula(t *testing.T) {
	prev := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })

	for _, tc := range []struct {
		gomaxprocs int
		want       int
	}{
		{1, 32},
		{8, 32},
		{9, 36},
		{16, 64},
	} {
		runtime.GOMAXPROCS(tc.gomaxprocs)
		s := config.ServerConfig{}
		if got := s.EffectiveMaxConcurrentDecodes(); got != tc.want {
			t.Fatalf("GOMAXPROCS=%d: EffectiveMaxConcurrentDecodes() = %d, want %d", tc.gomaxprocs, got, tc.want)
		}
		// Explicit configuration always wins over the formula.
		s.MaxConcurrentDecodes = 7
		if got := s.EffectiveMaxConcurrentDecodes(); got != 7 {
			t.Fatalf("GOMAXPROCS=%d explicit: EffectiveMaxConcurrentDecodes() = %d, want 7", tc.gomaxprocs, got)
		}
	}
}

func TestServerConfig_effectiveDecodeQueueLimits(t *testing.T) {
	t.Parallel()

	unset := config.ServerConfig{}
	if got := unset.EffectiveMaxDecodeWaiters(); got != config.DefaultMaxDecodeWaiters {
		t.Fatalf("unset EffectiveMaxDecodeWaiters() = %d, want %d", got, config.DefaultMaxDecodeWaiters)
	}
	if got := unset.EffectiveMaxDecodeWait(); got != config.DefaultMaxDecodeWait {
		t.Fatalf("unset EffectiveMaxDecodeWait() = %v, want %v", got, config.DefaultMaxDecodeWait)
	}

	strict := config.ServerConfig{MaxDecodeWaiters: ptrIntForTest(0), MaxDecodeWait: "500ms"}
	if got := strict.EffectiveMaxDecodeWaiters(); got != 0 {
		t.Fatalf("explicit zero EffectiveMaxDecodeWaiters() = %d, want 0 (strict fail-fast)", got)
	}
	if got := strict.EffectiveMaxDecodeWait(); got != 500*time.Millisecond {
		t.Fatalf("EffectiveMaxDecodeWait() = %v, want 500ms", got)
	}

	custom := config.ServerConfig{MaxDecodeWaiters: ptrIntForTest(42)}
	if got := custom.EffectiveMaxDecodeWaiters(); got != 42 {
		t.Fatalf("EffectiveMaxDecodeWaiters() = %d, want 42", got)
	}

	negative := config.ServerConfig{MaxDecodeWaiters: ptrIntForTest(-3), MaxDecodeWait: "-1s"}
	if got := negative.EffectiveMaxDecodeWaiters(); got != 0 {
		t.Fatalf("negative EffectiveMaxDecodeWaiters() = %d, want 0 clamped (strict)", got)
	}
	if got := negative.EffectiveMaxDecodeWait(); got != config.DefaultMaxDecodeWait {
		t.Fatalf("negative EffectiveMaxDecodeWait() = %v, want %v default", got, config.DefaultMaxDecodeWait)
	}
}

func TestServerConfig_effectiveLimitsBeforeValidate(t *testing.T) {
	t.Parallel()

	s := config.ServerConfig{}
	if got, want := s.EffectiveMaxConcurrentDecodes(), max(32, 4*runtime.GOMAXPROCS(0)); got != want {
		t.Fatalf("EffectiveMaxConcurrentDecodes() = %d, want %d", got, want)
	}
	if got := s.EffectiveMaxInflightDecodeBytes(); got != config.DefaultMaxInflightDecodeBytes {
		t.Fatalf("EffectiveMaxInflightDecodeBytes() = %d, want %d", got, config.DefaultMaxInflightDecodeBytes)
	}
	if got := s.EffectiveMaxPendingWireEvents(); got != 0 {
		t.Fatalf("EffectiveMaxPendingWireEvents() = %d, want 0 (unlimited)", got)
	}
	if got := s.EffectiveMaxRequestBodyBytesForBudget(); got != 32<<20 {
		t.Fatalf("EffectiveMaxRequestBodyBytesForBudget() = %d, want %d", got, 32<<20)
	}
}
