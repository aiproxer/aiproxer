package policy

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

func enabledPolicy() (Defaults, HardMaxima) {
	return Defaults{Enabled: true, Preserve: Categories{Plan: true}, Extractor: Extractor{Route: "route:default"}}, HardMaxima{Enabled: true, Preserve: Categories{Plan: true}}
}

// TestResolve_untrustedViewIgnoresLabels proves a view without an authoritative
// session cannot self-authorize an override, whether it is supplied explicitly
// or carried on the context.
func TestResolve_untrustedViewIgnoresLabels(t *testing.T) {
	t.Parallel()
	defaults, maxima := enabledPolicy()
	view := session.SessionView{Labels: map[string]string{LabelEnabled: "false"}}
	effective, err := Resolve(context.Background(), defaults, maxima, view)
	if err != nil {
		t.Fatal(err)
	}
	if !effective.Enabled || effective.TrustedSession {
		t.Fatalf("untrusted view changed policy: %+v", effective)
	}
}

// TestResolve_explicitViewNeedsNoContextView proves the resolver needs no
// context-attached view when the caller supplies one: the explicit view is the
// only label source, and a zero view carries no override authority.
func TestResolve_explicitViewNeedsNoContextView(t *testing.T) {
	t.Parallel()
	defaults, maxima := enabledPolicy()
	disabled, err := Resolve(context.Background(), defaults, maxima, session.SessionView{AuthoritativeSessionID: "session-1", Labels: map[string]string{LabelEnabled: "false"}})
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled {
		t.Fatalf("trusted disable was lost: %+v", disabled)
	}
	zero, err := Resolve(context.Background(), defaults, maxima, session.SessionView{})
	if err != nil {
		t.Fatal(err)
	}
	if !zero.Enabled || zero.TrustedSession {
		t.Fatalf("zero view changed policy: %+v", zero)
	}
}

// TestResolve_hardMaximaWin proves the operator ceiling still disables the
// feature regardless of labels.
func TestResolve_hardMaximaWin(t *testing.T) {
	t.Parallel()
	defaults, _ := enabledPolicy()
	maxima := HardMaxima{Enabled: false}
	view := session.SessionView{AuthoritativeSessionID: "session-1", Labels: map[string]string{LabelEnabled: "true"}}
	effective, err := Resolve(context.Background(), defaults, maxima, view)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Enabled {
		t.Fatalf("hard-off maxima was overridden: %+v", effective)
	}
}

// TestResolve_mergesContextOverrideAndViewLabels proves one resolver consumes
// both trusted inputs, so a caller that supplies the view does not lose the
// context override.
func TestResolve_mergesContextOverrideAndViewLabels(t *testing.T) {
	t.Parallel()
	defaults, maxima := enabledPolicy()
	ctx := WithTrustedOverride(context.Background(), Override{Enabled: SomeBool(false)})
	view := session.SessionView{AuthoritativeSessionID: "session-1", Labels: map[string]string{LabelPlan: "false"}}
	effective, err := Resolve(ctx, defaults, maxima, view)
	if err != nil {
		t.Fatal(err)
	}
	if effective.Enabled {
		t.Fatalf("context override was ignored when a view was supplied: %+v", effective)
	}
	if effective.Preserve.Plan {
		t.Fatalf("view label was ignored when an override was supplied: %+v", effective.Preserve)
	}
}

// TestResolve_allocatesNothing proves policy resolution is a value computation:
// no pointer presence, no defensive clone, no label-map copy. This keeps the
// per-request admission gate and every callback seam free of per-turn heap work.
func TestResolve_allocatesNothing(t *testing.T) {
	defaults, maxima := enabledPolicy()
	labels := make(map[string]string, 32)
	for i := range 32 {
		labels["other.feature."+string(rune('a'+i%26))] = "on"
	}
	view := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", Labels: labels}
	ctx := WithTrustedOverride(context.Background(), Override{
		Enabled: SomeBool(true),
		Limits:  LimitOverride{MaxInputTokens: SomeInt(6000), Timeout: SomeDuration(2)},
	})
	if allocs := testing.AllocsPerRun(200, func() { _, _ = Resolve(ctx, defaults, maxima, view) }); allocs != 0 {
		t.Fatalf("Resolve allocated %v times, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() { _, _ = Resolve(context.Background(), defaults, maxima, view) }); allocs != 0 {
		t.Fatalf("Resolve without override allocated %v times, want 0", allocs)
	}
}
