package compactioncontinuity

import (
	"context"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/policy"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

func admissionViewCtx(labels map[string]string) (context.Context, session.SessionView) {
	view := session.SessionView{
		AuthoritativeSessionID: "session-1",
		ALegID:                 "leg-1",
		TurnID:                 "turn-1",
		Labels:                 labels,
	}
	return session.WithSessionView(context.Background(), view), view
}

func unrelatedAdmissionLabels(n int) map[string]string {
	labels := make(map[string]string, n)
	for i := range n {
		labels[fmt.Sprintf("other.feature.%d", i)] = "on"
	}
	return labels
}

// TestAdmitCompactionTurnResolvesTheSamePolicyAsCallbacks pins the invariant
// that the per-turn gate and the callbacks it gates cannot disagree. Both must
// consume the same trusted override channel and the same label source, so an
// override that disables continuity disables the work, not only the callbacks.
func TestAdmitCompactionTurnResolvesTheSamePolicyAsCallbacks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		enabled  bool
		labels   map[string]string
		override *policy.Override
		want     bool
	}{
		{name: "operator-off-is-hard-off", enabled: false, want: false},
		{name: "operator-on-admits", enabled: true, want: true},
		{name: "trusted-label-disable", enabled: true, labels: map[string]string{policy.LabelEnabled: "false"}, want: false},
		{name: "unrelated-labels-admit", enabled: true, labels: unrelatedAdmissionLabels(8), want: true},
		{
			name:     "trusted-override-disable",
			enabled:  true,
			override: &policy.Override{Enabled: policy.SomeBool(false)},
			want:     false,
		},
		{
			name:     "trusted-override-disable-beats-enable-label",
			enabled:  true,
			labels:   map[string]string{policy.LabelEnabled: "true"},
			override: &policy.Override{Enabled: policy.SomeBool(false)},
			want:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newAdmissionPlugin(t, tc.enabled)
			ctx, view := admissionViewCtx(tc.labels)
			if tc.override != nil {
				ctx = policy.WithTrustedOverride(ctx, *tc.override)
			}

			_, callbacksEnabled := p.effectiveConfig(ctx)
			gateEnabled := p.AdmitCompactionTurn(ctx, view)

			if gateEnabled != tc.want {
				t.Fatalf("AdmitCompactionTurn()=%v want %v", gateEnabled, tc.want)
			}
			if gateEnabled != callbacksEnabled {
				t.Fatalf("gate=%v disagrees with callback resolver=%v: the turn would run detection the callbacks then decline", gateEnabled, callbacksEnabled)
			}
		})
	}
}

// TestAdmitCompactionTurnRunsNoAllocations keeps the gate's cost at the level
// the off-path evidence claims: resolving a boolean must not materialise a
// policy value, even with unrelated labels and enforced label merging.
func TestAdmitCompactionTurnRunsNoAllocations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		labels  map[string]string
	}{
		{name: "operator-off", enabled: false},
		{name: "admitted", enabled: true, labels: unrelatedAdmissionLabels(32)},
		{name: "session-declined", enabled: true, labels: map[string]string{policy.LabelEnabled: "false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newAdmissionPlugin(t, tc.enabled)
			ctx, view := admissionViewCtx(tc.labels)
			allocs := testing.AllocsPerRun(200, func() { _ = p.AdmitCompactionTurn(ctx, view) })
			if allocs != 0 {
				t.Fatalf("AdmitCompactionTurn allocated %v times per request, want 0", allocs)
			}
		})
	}
}
