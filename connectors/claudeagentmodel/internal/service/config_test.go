package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connector-support/acp"
)

// absYAMLPath returns a platform-absolute path quoted for a YAML
// double-quoted scalar. A slash-rooted literal such as /opt/claude is not
// absolute on Windows (no volume name), so fixtures must build the path.
func absYAMLPath(t *testing.T, elem ...string) string {
	t.Helper()
	return strconv.Quote(filepath.Join(append([]string{t.TempDir()}, elem...)...))
}

func TestParseConfigYAML_DefaultsAndBounds(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte(fmt.Sprintf(`
executable: %s
admin_policy: honor
default_workspace: %s
`, absYAMLPath(t, "claude"), absYAMLPath(t, "workspace"))))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CredentialSource != "host_login" || cfg.AdminPolicy != "honor" ||
		cfg.MaxRuntimes != DefaultMaxRuntimes || cfg.TurnWaitSeconds != DefaultTurnWaitSeconds ||
		cfg.PendingTTLSeconds != DefaultPendingTTLSeconds || cfg.IdleTimeoutSeconds != DefaultIdleTimeoutSeconds ||
		cfg.StrictSemantics {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigYAML_ZeroBoundsUseDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte(fmt.Sprintf(`
executable: %s
admin_policy: honor
max_runtimes: 0
turn_wait_seconds: 0
pending_ttl_seconds: 0
idle_timeout_seconds: 0
`, absYAMLPath(t, "claude"))))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxRuntimes != DefaultMaxRuntimes || cfg.TurnWaitSeconds != DefaultTurnWaitSeconds ||
		cfg.PendingTTLSeconds != DefaultPendingTTLSeconds || cfg.IdleTimeoutSeconds != DefaultIdleTimeoutSeconds {
		t.Fatalf("zero bounds were not defaulted: %+v", cfg)
	}
}

func TestParseConfigYAML_RejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"missing executable": `admin_policy: honor`,
		"relative executable": `executable: bin/claude
admin_policy: honor`,
		"unknown key": `executable: /opt/claude
admin_policy: honor
node_script: /tmp/hijack.mjs`,
		"bad admin policy": `executable: /opt/claude
admin_policy: ignore`,
		"bad credential source": `executable: /opt/claude
admin_policy: honor
credential_source: gateway`,
		"relative workspace": `executable: /opt/claude
admin_policy: honor
default_workspace: relative/path`,
		"max runtimes too high": `executable: /opt/claude
admin_policy: honor
max_runtimes: 65`,
		"negative wait": `executable: /opt/claude
admin_policy: honor
turn_wait_seconds: -1`,
		"negative pending ttl": `executable: /opt/claude
admin_policy: honor
pending_ttl_seconds: -1`,
		"negative idle timeout": `executable: /opt/claude
admin_policy: honor
idle_timeout_seconds: -1`,
		"sub-nanosecond wait": `executable: /opt/claude
admin_policy: honor
turn_wait_seconds: 1e-10`,
		"sub-nanosecond pending ttl": `executable: /opt/claude
admin_policy: honor
pending_ttl_seconds: 1e-10`,
		"sub-nanosecond idle timeout": `executable: /opt/claude
admin_policy: honor
idle_timeout_seconds: 1e-10`,
		"pending too high": `executable: /opt/claude
admin_policy: honor
pending_ttl_seconds: 86401`,
		"multiple documents": `executable: /opt/claude
admin_policy: honor
---
executable: /opt/other`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw = strings.ReplaceAll(raw, "/opt/claude", absYAMLPath(t, "claude"))
			if _, err := ParseConfigYAML([]byte(raw)); err == nil {
				t.Fatalf("expected rejection for %q", name)
			}
		})
	}
}

func TestParseConfigYAML_RejectsOversize(t *testing.T) {
	t.Parallel()
	_, err := ParseConfigYAML([]byte("executable: /opt/claude\n# " + strings.Repeat("x", 64<<10)))
	if err == nil {
		t.Fatal("expected oversize rejection")
	}
}

func TestBuildEnv_IsolatesUnapprovedHostVariables(t *testing.T) {
	t.Parallel()
	env, err := buildEnv([]string{
		"PATH=/usr/bin",
		"HOME=/home/test",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:8080",
		"NODE_OPTIONS=--require /tmp/hijack.js",
		"CLAUDE_CODE_SIMPLE=1",
		"SECRET_TOKEN=leak",
	}, "", "host_login")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"ANTHROPIC_BASE_URL", "NODE_OPTIONS", "CLAUDE_CODE_SIMPLE", "SECRET_TOKEN"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("environment leaked %s: %v", forbidden, env)
		}
	}
	for _, required := range []string{"PATH=/usr/bin", "HOME=/home/test", "CLAUDE_CODE_DISABLE_CLAUDE_MDS=1", "ENABLE_TOOL_SEARCH=false"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("environment missing %s: %v", required, env)
		}
	}
}

func TestBuildEnv_APKeyIsExplicitAndEncodedOnce(t *testing.T) {
	t.Parallel()
	env, err := buildEnv([]string{"PATH=/usr/bin", "HOME=/home/test"}, "sk-ant-test", "api_key")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range env {
		if entry == "ANTHROPIC_API_KEY=sk-ant-test" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("api key entries = %d, env=%v", count, env)
	}
}

func TestBuildEnv_HostLoginRequiresHome(t *testing.T) {
	t.Parallel()
	if _, err := buildEnv([]string{"PATH=/usr/bin"}, "", "host_login"); err == nil {
		t.Fatal("expected missing home rejection")
	}
}

// TestParseConfigYAML_AcceptsOneNanosecondTimers pins the smallest accepted
// timer: one nanosecond is representable, while a positive value below it must
// be rejected before the engine runs.
func TestParseConfigYAML_AcceptsOneNanosecondTimers(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfigYAML([]byte(fmt.Sprintf(`
executable: %s
admin_policy: honor
turn_wait_seconds: 1e-9
pending_ttl_seconds: 1e-9
idle_timeout_seconds: 1e-9
`, absYAMLPath(t, "claude"))))
	if err != nil {
		t.Fatal(err)
	}
	turnWait, pendingTTL, idleTimeout, err := cfg.durations()
	if err != nil {
		t.Fatal(err)
	}
	if turnWait != time.Nanosecond || pendingTTL != time.Nanosecond || idleTimeout != time.Nanosecond {
		t.Fatalf("durations = %v, %v, %v; want 1ns each", turnWait, pendingTTL, idleTimeout)
	}
}

// TestDurations_ResolvesThroughTheSingleBoundary pins that accepted operator
// timers keep their exact sub-second values.
func TestDurations_ResolvesThroughTheSingleBoundary(t *testing.T) {
	t.Parallel()
	turnWait, pendingTTL, idleTimeout, err := (Config{
		TurnWaitSeconds:    1.5,
		PendingTTLSeconds:  0.2,
		IdleTimeoutSeconds: 30,
	}).durations()
	if err != nil {
		t.Fatal(err)
	}
	if turnWait != 1500*time.Millisecond || pendingTTL != 200*time.Millisecond || idleTimeout != 30*time.Second {
		t.Fatalf("durations = %v, %v, %v", turnWait, pendingTTL, idleTimeout)
	}
}

// TestDurations_RejectsTimersADurationCannotCarry pins the conversion boundary
// for a Config built outside ParseConfigYAML: an unrepresentable value must
// fail closed instead of narrowing to a negative duration.
func TestDurations_RejectsTimersADurationCannotCarry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "turn wait", cfg: Config{TurnWaitSeconds: 1e10}},
		{name: "pending ttl", cfg: Config{PendingTTLSeconds: 1e10}},
		{name: "idle timeout", cfg: Config{IdleTimeoutSeconds: 1e10}},
		{name: "turn wait sub-nanosecond", cfg: Config{TurnWaitSeconds: 1e-10}},
		{name: "pending ttl sub-nanosecond", cfg: Config{PendingTTLSeconds: 1e-10}},
		{name: "idle timeout sub-nanosecond", cfg: Config{IdleTimeoutSeconds: 1e-10}},
		{name: "nan", cfg: Config{TurnWaitSeconds: math.NaN()}},
		{name: "inf", cfg: Config{TurnWaitSeconds: math.Inf(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, _, err := tc.cfg.durations(); !errors.Is(err, acp.ErrInvalidTimer) {
				t.Fatalf("error = %v, want ErrInvalidTimer", err)
			}
		})
	}
}

// TestNewEngine_FailsClosedOnUnrepresentableTimer proves the configured engine
// refuses a Config the parser would never produce, before any runtime probe.
func TestNewEngine_FailsClosedOnUnrepresentableTimer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"idle timeout unrepresentable", func(cfg *Config) { cfg.IdleTimeoutSeconds = 1e10 }},
		{"turn wait sub-nanosecond", func(cfg *Config) { cfg.TurnWaitSeconds = 1e-10 }},
		{"pending ttl sub-nanosecond", func(cfg *Config) { cfg.PendingTTLSeconds = 1e-10 }},
		{"idle timeout sub-nanosecond", func(cfg *Config) { cfg.IdleTimeoutSeconds = 1e-10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig(t)
			tc.mutate(&cfg)
			deps := testDeps(t)
			probes := 0
			deps.probe = func(context.Context, Config, sidecarLocation) (runtimeIdentity, error) {
				probes++
				return runtimeIdentity{NodeVersion: "22.0.0", CLIVersion: "2.1.311", SDKVersion: pinnedSDKVersion}, nil
			}
			if _, err := newEngine(context.Background(), cfg, nil, deps); !errors.Is(err, acp.ErrInvalidTimer) {
				t.Fatalf("newEngine error = %v, want ErrInvalidTimer", err)
			}
			if probes != 0 {
				t.Fatalf("runtime probe ran %d times for an invalid timer", probes)
			}
		})
	}
}

// TestTurnWait_RejectsTimersADurationCannotCarry pins the second conversion
// site: the admission wait must not narrow an unrepresentable value either.
func TestTurnWait_RejectsTimersADurationCannotCarry(t *testing.T) {
	t.Parallel()
	eng := &engine{cfg: Config{TurnWaitSeconds: 1e10}}
	if _, err := eng.turnWait(); !errors.Is(err, acp.ErrInvalidTimer) {
		t.Fatalf("turnWait error = %v, want ErrInvalidTimer", err)
	}
}

// TestTurnWait_NonPositiveKeepsDefault pins the documented default that applies
// when no wait was configured.
func TestTurnWait_NonPositiveKeepsDefault(t *testing.T) {
	t.Parallel()
	got, err := (&engine{}).turnWait()
	if err != nil || got != DefaultTurnWaitSeconds*time.Second {
		t.Fatalf("turnWait = %v, %v; want %v, nil", got, err, DefaultTurnWaitSeconds*time.Second)
	}
}
