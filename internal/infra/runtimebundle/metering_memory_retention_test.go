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
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// TestBuildMeteringRuntime_MemoryEvictionLogged claims that the memory
// metering runtime honours metering.journal.max_retained_facts from config
// and logs each retention compaction (dropped-fact count included), so
// eviction is never silent in production.
//
// Source: VISION.md — no hidden degradation (logged, observable,
// operator-configurable); memory store window semantics.
// Mutants: drop the OnEvict wiring (no log line); drop the
// MaxRetainedFacts pass-through (no eviction at 17 facts under the
// 10,000 default, hence no log line).
func TestBuildMeteringRuntime_MemoryEvictionLogged(t *testing.T) {
	t.Parallel()
	owner, _ := newTestProcessOwner()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := &config.Config{Metering: config.MeteringConfig{
		Enabled: true,
		Journal: config.MeteringJournalConfig{Store: "memory", MaxRetainedFacts: 16},
	}}
	rt, err := buildMeteringRuntime(owner, context.Background(), cfg, log, time.Now, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 1; i <= 17; i++ {
		fact := metering.Fact{
			FactID:      fmt.Sprintf("fact-%02d", i),
			StreamID:    "stream-metering-log",
			Sequence:    int64(i),
			Kind:        metering.FactKindDelta,
			Perspective: metering.PerspectiveCustomer,
			Boundary:    metering.BoundaryFrontendIngress,
			Lifecycle:   metering.LifecycleLogicalRequest,
			Correlation: metering.Correlation{RequestID: "req-log"},
			Scope:       scope.PrincipalScopeView{PrincipalID: scope.Known("p1")},
			Quantities: []metering.Quantity{{
				Component: metering.ComponentInputToken,
				Unit:      metering.UnitToken,
				Value:     10,
				Present:   true,
			}},
			Source:    metering.SourceObserved,
			Authority: metering.AuthorityAuthoritative,
			Presence:  metering.PresencePresent,
		}
		if err := rt.Recorder.Append(ctx, fact); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "metering memory journal evicted oldest facts") || !strings.Contains(out, "evicted=9") {
		t.Fatalf("eviction log = %q, want eviction warning with evicted=9", out)
	}
}
