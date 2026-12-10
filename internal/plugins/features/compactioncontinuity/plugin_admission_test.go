package compactioncontinuity

import (
	"context"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/policy"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// admissionCapable mirrors the optional structural admission capability the
// runtime consumes without the feature tree importing internal/core.
type admissionCapable interface {
	AdmitCompactionTurn(context.Context, session.SessionView) bool
}

func newAdmissionPlugin(t *testing.T, enabled bool) *Plugin {
	t.Helper()
	cfg, err := (Config{Extractor: ExtractorConfig{Enabled: enabled, Route: "route:default"}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, &openParentFake{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func admittedTurn(t *testing.T, p *Plugin, view session.SessionView) bool {
	t.Helper()
	admitter, ok := any(p).(admissionCapable)
	if !ok {
		t.Fatalf("%T must implement the optional AdmitCompactionTurn admission method", p)
	}
	return admitter.AdmitCompactionTurn(session.WithSessionView(context.Background(), view), view)
}

// TestAdmitCompactionTurn mirrors the effective request policy from trusted
// metadata only: the operator extractor ceiling is a hard-off and a trusted
// session disable is honored.
func TestAdmitCompactionTurn(t *testing.T) {
	t.Parallel()
	trusted := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", TurnID: "turn-1"}

	cases := []struct {
		name    string
		enabled bool
		labels  map[string]string
		want    bool
	}{
		{name: "extractor-disabled-is-hard-off", enabled: false, want: false},
		{name: "enabled-default", enabled: true, want: true},
		{name: "enabled-with-unrelated-labels", enabled: true, labels: map[string]string{"other.feature": "on"}, want: true},
		{name: "trusted-session-disable", enabled: true, labels: map[string]string{policy.LabelEnabled: "false"}, want: false},
		{name: "unparsable-enable-label-is-ignored", enabled: true, labels: map[string]string{policy.LabelEnabled: "not-a-bool"}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newAdmissionPlugin(t, tc.enabled)
			view := trusted
			view.Labels = tc.labels
			if got := admittedTurn(t, p, view); got != tc.want {
				t.Fatalf("AdmitCompactionTurn()=%v want %v", got, tc.want)
			}
		})
	}
}

// TestAdmitCompactionTurn_nilParent proves an unbound plugin never authorizes
// detection work.
func TestAdmitCompactionTurn_nilParent(t *testing.T) {
	t.Parallel()
	cfg, err := (Config{Extractor: ExtractorConfig{Enabled: true, Route: "route:default"}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	p := &Plugin{cfg: cfg}
	if admittedTurn(t, p, session.SessionView{AuthoritativeSessionID: "session-1"}) {
		t.Fatal("a plugin without a bound parent must not admit continuity work")
	}
}

// TestAdmitCompactionTurn_borrowsView proves admission reads the supplied view
// without cloning or mutating its labels.
func TestAdmitCompactionTurn_borrowsView(t *testing.T) {
	t.Parallel()
	p := newAdmissionPlugin(t, true)
	labels := map[string]string{policy.LabelEnabled: "true", "other.feature": "on"}
	view := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", Labels: labels}
	if !admittedTurn(t, p, view) {
		t.Fatal("explicit trusted enable label must be admitted")
	}
	if len(labels) != 2 || labels[policy.LabelEnabled] != "true" || labels["other.feature"] != "on" {
		t.Fatalf("admission mutated the borrowed label map: %v", labels)
	}
}

// TestAdmitCompactionTurn_operatorHardOffNoAllocations proves the operator
// hard-off path reads the borrowed view without cloning its label map.
func TestAdmitCompactionTurn_operatorHardOffNoAllocations(t *testing.T) {
	p := newAdmissionPlugin(t, false)
	labels := make(map[string]string, 32)
	for i := range 32 {
		labels[fmt.Sprintf("other.feature.%d", i)] = "on"
	}
	view := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", Labels: labels}
	admitter, ok := any(p).(admissionCapable)
	if !ok {
		t.Fatalf("%T must implement the optional AdmitCompactionTurn admission method", p)
	}
	ctx := session.WithSessionView(context.Background(), view)
	allocs := testing.AllocsPerRun(100, func() { _ = admitter.AdmitCompactionTurn(ctx, view) })
	if allocs != 0 {
		t.Fatalf("operator hard-off admission allocated %v times, want 0", allocs)
	}
}
