package runtimebundle

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

// TestBuildControlPlaneRuntime_MemoryEvictionLogged claims that the memory
// control-plane runtime honours control_plane.max_retained_events from config
// and logs each retention compaction with the dropped-event count, so eviction
// is never silent in production.
//
// Source: VISION.md — no hidden degradation (logged, observable,
// operator-configurable); MemoryConfig.MaxRetainedEvents window semantics.
// Mutants: drop the OnEvict wiring (no log line); drop the MaxRetainedEvents
// pass-through (no eviction at 17 events under the 10,000 default, hence no
// log line).
func TestBuildControlPlaneRuntime_MemoryEvictionLogged(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := &config.Config{ControlPlane: config.ControlPlaneConfig{
		Enabled:           true,
		Store:             "memory",
		RecordingPolicy:   "best_effort",
		MaxRetainedEvents: 16,
	}}
	rt, err := buildControlPlaneRuntime(controlPlaneBuildInput{
		StartupContext: context.Background(),
		Cfg:            cfg,
		Log:            log,
	})
	if err != nil {
		t.Fatalf("buildControlPlaneRuntime: %v", err)
	}
	if rt == nil || rt.recorder == nil || rt.normalizer == nil {
		t.Fatal("memory control-plane runtime missing wired handles")
	}
	t.Cleanup(func() {
		if rt.closer != nil {
			_ = rt.closer()
		}
	})

	ctx := context.Background()
	for i := 1; i <= 17; i++ {
		ev, err := rt.normalizer.FromUsage(usage.Event{
			TraceID:      fmt.Sprintf("cp-retention-trace-%d", i),
			ALegID:       "cp-retention-a",
			BLegID:       fmt.Sprintf("cp-retention-b-%d", i),
			SessionID:    "cp-retention-session",
			BackendID:    "cp-retention-backend",
			FrontendID:   "cp-retention-frontend",
			Model:        "cp-retention-model",
			AttemptSeq:   1,
			RecordedAt:   time.Unix(int64(1000+i), 0).UTC(),
			InputTokens:  10 + i,
			OutputTokens: 2,
			Scope:        scope.PrincipalScopeView{SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient, PrincipalID: scope.Known("fixture")},
		})
		if err != nil {
			t.Fatalf("normalize event %d: %v", i, err)
		}
		res, err := rt.recorder.RecordBestEffort(ctx, ev)
		if err != nil {
			t.Fatalf("record event %d: %v", i, err)
		}
		if res.Dedupe != cp.DedupeInserted {
			t.Fatalf("record event %d dedupe = %q, want inserted", i, res.Dedupe)
		}
	}

	out := logs.String()
	if !strings.Contains(out, "control plane memory store evicted oldest events") || !strings.Contains(out, "evicted=9") {
		t.Fatalf("eviction log = %q, want eviction warning with evicted=9", out)
	}
}
