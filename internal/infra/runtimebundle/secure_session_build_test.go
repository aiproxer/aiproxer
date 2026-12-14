package runtimebundle_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	secureapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

const testSecureKey32 = "01234567890123456789012345678901"

func testRuntimeBundlePlugins() config.PluginsConfig {
	return config.PluginsConfig{
		Backends: []config.PluginConfig{{ID: "openai-responses", Enabled: false}},
	}
}

func TestBuild_secureSession_alwaysWiresManager(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	ex := b.Executor()
	if ex.SecureSession == nil || ex.SessionDenialMapper == nil {
		t.Fatalf("expected secure-session wiring, mgr=%v mapper_set=%v", ex.SecureSession, ex.SessionDenialMapper != nil)
	}
	if !ex.SyntheticLocalPrincipal {
		t.Fatal("expected synthetic local principal on loopback + memory secure session defaults")
	}
	if runtimebundle.CandidateSecureSessionStore(b) == nil {
		t.Fatalf("expected Built.SecureSessionStore, got nil")
	}
}

func TestBuild_secureSessionMemory_rejectsShortConfiguredFingerprintKey(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Store:               "memory",
			TokenFingerprintKey: "short",
		},
	}
	_, _, err := processAndCandidateErr(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	if err == nil || !strings.Contains(err.Error(), "token_fingerprint_key") {
		t.Fatalf("want token_fingerprint_key error, got %v", err)
	}
}

func TestBuild_nonLoopbackExplicitBindDisablesSyntheticLocalPrincipal(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "0.0.0.0:8080", AuthMode: config.AuthModeExternal},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Enabled:             config.BoolPtr(true),
			Store:               "memory",
			TokenFingerprintKey: testSecureKey32,
		},
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
		Auth:           runtimebundle.AuthOptions{RemoteDecider: &testkit.StubRemoteDecider{}},
	})
	if b.Executor().SyntheticLocalPrincipal {
		t.Fatal("non-loopback bind must not enable synthetic local principal")
	}
	if config.IsExplicitLoopbackListenAddress("0.0.0.0:8080") {
		t.Fatal("test precondition: fixture address must not be classified as explicit loopback")
	}
}

func TestBuild_nonLoopback_unauthenticatedExecuteSessionDenial(t *testing.T) {
	t.Parallel()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	var empty yaml.Node
	if err := yaml.Unmarshal([]byte(testOpenAIBackendYAML()), &empty); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Access:     config.AccessConfig{Mode: "multi_user"},
		Auth:       config.AuthConfig{Handler: "remote", RequiredLevel: "api_key"},
		Server:     config.ServerConfig{Address: "0.0.0.0:8080", AuthMode: config.AuthModeExternal},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{
				Kind: "openai-responses", ID: "stub-be", Enabled: true, Config: empty,
			}},
		},
		SecureSession: config.SecureSessionConfig{
			Enabled:             config.BoolPtr(true),
			Store:               "memory",
			TokenFingerprintKey: testSecureKey32,
		},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: reg,
		Auth:           runtimebundle.AuthOptions{RemoteDecider: &testkit.StubRemoteDecider{}},
	})
	if b.Executor().SyntheticLocalPrincipal {
		t.Fatal("non-loopback bind must not enable synthetic local principal")
	}
	ctx := context.Background()
	call := &aipapi.Call{
		Session: aipapi.SessionRef{ClientSessionID: "noloop"},
		Route:   aipapi.RouteIntent{Selector: "stub-be:gpt-4o-mini"},
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	_, err := b.Executor().Execute(ctx, call)
	if err == nil {
		t.Fatal("expected error")
	}
	if !aipapi.IsSessionDenial(err) {
		t.Fatalf("want session denial, got %T %v", err, err)
	}
}

func TestBuild_secureSessionMemory_wiresManagerDenialMapperAndStore(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: ":0"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Enabled:             config.BoolPtr(true),
			Store:               "memory",
			TokenFingerprintKey: testSecureKey32,
		},
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	ex := b.Executor()
	if ex.SecureSession == nil {
		t.Fatal("expected secure session manager")
	}
	if ex.SyntheticLocalPrincipal {
		t.Fatal("non-loopback bind must not enable synthetic local principal")
	}
	if ex.SecureSessionRecorder == nil {
		t.Fatal("expected recorder wired for memory store (non-durable recording)")
	}
	if ex.SecureSessionRecordingMandatory {
		t.Fatal("expected recording not mandatory for memory when audit_durability is not durable")
	}
	if ex.SecureSessionStreamRecording != secureapp.StreamRecordingBoundary {
		t.Fatalf("expected boundary stream recording by default, got %q", ex.SecureSessionStreamRecording)
	}
	assertRecorderStreamModeMatchesExecutor(t, ex.SecureSessionRecorder, ex.SecureSessionStreamRecording)
	if ex.SessionDenialMapper == nil {
		t.Fatal("expected SessionDenialMapper")
	}
	if runtimebundle.CandidateSecureSessionStore(b) == nil {
		t.Fatal("expected Built.SecureSessionStore for diagnostics when secure session enabled")
	}
}

func TestBuild_secureSessionMemory_appliesRetentionLimits(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:  config.ServerConfig{Address: "127.0.0.1:0"},
		Routing: config.RoutingConfig{MaxAttempts: 3},
		Plugins: testRuntimeBundlePlugins(),
		Observability: config.ObservabilityConfig{
			Metrics: config.MetricsConfig{Enabled: true},
		},
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Store:                    "memory",
			TokenFingerprintKey:      testSecureKey32,
			MemoryMaxSessions:        1,
			MemoryMaxItemsPerSession: 1,
			MemoryMaxEvidenceBytes:   4096,
		},
	}
	_, built := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	store := runtimebundle.CandidateSecureSessionStore(built)
	if store == nil {
		t.Fatal("expected secure-session store")
	}
	ctx := context.Background()
	first := domain.CreateRecord{
		SessionID: "first", Owner: domain.PrincipalRef{ID: "owner"},
		Policy: domain.PolicyMetadata{TranscriptEnabled: true}, ResumeEligible: true,
		CreatedAt: time.Unix(1, 0),
	}
	second := first
	second.SessionID = "second"
	second.ResumeFingerprint[0] = 1
	second.CreatedAt = time.Unix(2, 0)
	if _, err := store.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByID(ctx, first.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("first session: got %v want eviction", err)
	}
	if err := store.AppendAudit(ctx, domain.AuditItem{
		SessionID: second.SessionID, TurnID: "turn", Seq: 1, Result: strings.Repeat("x", 4096),
	}); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("append at configured byte cap: got %v want ErrEvidenceRetentionLimit", err)
	}
	if err := store.AppendTranscript(ctx, domain.TranscriptItem{
		SessionID: second.SessionID, TurnID: "turn", Seq: 1, EventKind: "client.input",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAudit(ctx, domain.AuditItem{
		SessionID: second.SessionID, TurnID: "turn", Seq: 1, Action: "turn_outcome",
	}); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("append at configured item cap: got %v want ErrStorageUnavailable", err)
	}
	families, err := built.Metrics().Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]float64, 2)
	for _, family := range families {
		switch family.GetName() {
		case "aip_secure_session_memory_sessions_evicted_total", "aip_secure_session_memory_items_rejected_total":
			values[family.GetName()] = family.Metric[0].GetCounter().GetValue()
		}
	}
	if got := values["aip_secure_session_memory_sessions_evicted_total"]; got != 1 {
		t.Fatalf("session eviction metric: got %v want 1", got)
	}
	if got := values["aip_secure_session_memory_items_rejected_total"]; got != 2 {
		t.Fatalf("item rejection metric: got %v want 2", got)
	}
}

func TestBuild_secureSessionSQLite_wiresRecorderAndMandatoryWhenAuditDurable(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "ss.db")
	cfg := &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Enabled:             config.BoolPtr(true),
			Store:               "sqlite",
			SQLitePath:          dbPath,
			TokenFingerprintKey: testSecureKey32,
			AuditDurability:     "durable",
		},
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	ex := b.Executor()
	if ex.SecureSessionRecorder == nil {
		t.Fatal("expected full recorder for sqlite")
	}
	if !ex.SecureSessionRecordingMandatory {
		t.Fatal("expected recording mandatory when audit_durability is durable")
	}
	if runtimebundle.CandidateSecureSessionStore(b) == nil {
		t.Fatal("expected CandidateRuntime.SecureSessionStore")
	}
	if err := b.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestBuild_secureSessionMemory_logsRetentionWithoutMetrics(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "127.0.0.1:0"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Store: "memory", TokenFingerprintKey: testSecureKey32,
			MemoryMaxSessions: 1, MemoryMaxItemsPerSession: 1,
		},
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	_, candidate := mustProcessAndCandidateLog(t, cfg, nil, logger)
	if candidate.Metrics() != nil {
		t.Fatal("expected metrics to be disabled")
	}
	store := runtimebundle.CandidateSecureSessionStore(candidate)
	ctx := t.Context()
	for i := range 4 {
		rec := domain.CreateRecord{
			SessionID: domain.SessionID(string(rune('a' + i))),
			Owner:     domain.PrincipalRef{ID: "owner"},
		}
		rec.ResumeFingerprint[0] = byte(i)
		if _, err := store.Create(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	item := domain.AuditItem{SessionID: "d", TurnID: "turn", Seq: 1, Action: "first"}
	if err := store.AppendAudit(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAudit(ctx, item); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("append at capacity = %v", err)
	}
	got := logs.String()
	if strings.Count(got, "event=session_evicted") != 2 ||
		!strings.Contains(got, "event=session_evicted total=2") ||
		!strings.Contains(got, "event=item_rejected total=1") {
		t.Fatalf("unexpected retention warnings: %s", got)
	}
}

func TestBuild_secureSessionStreamRecordingPerDeltaOptIn(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: ":0"},
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Plugins:    testRuntimeBundlePlugins(),
		Continuity: config.ContinuityConfig{InMemory: true},
		SecureSession: config.SecureSessionConfig{
			Enabled:             config.BoolPtr(true),
			Store:               "memory",
			TokenFingerprintKey: testSecureKey32,
			StreamRecording:     "per_delta",
		},
	}
	_, b := mustProcessAndCandidate(t, cfg, &runtimebundle.BuildOptions{
		PluginRegistry: pluginreg.NewRegistry(),
	})
	ex := b.Executor()
	if ex.SecureSessionStreamRecording != secureapp.StreamRecordingPerDelta {
		t.Fatalf("expected per-delta stream recording, got %q", ex.SecureSessionStreamRecording)
	}
	assertRecorderStreamModeMatchesExecutor(t, ex.SecureSessionRecorder, ex.SecureSessionStreamRecording)
}

func assertRecorderStreamModeMatchesExecutor(t *testing.T, recorder secureapp.GateRecording, threaded secureapp.StreamRecordingMode) {
	t.Helper()
	modeOf, ok := recorder.(interface {
		StreamRecordingMode() secureapp.StreamRecordingMode
	})
	if !ok {
		t.Fatalf("recorder %T does not expose StreamRecordingMode", recorder)
	}
	if got := modeOf.StreamRecordingMode(); got != threaded {
		t.Fatalf("recorder stream recording mode %q diverges from executor-threaded mode %q; pipeline skip and recorder guard must key off the same threaded value", got, threaded)
	}
}
