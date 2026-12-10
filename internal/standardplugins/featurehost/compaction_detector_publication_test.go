package featurehost_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/state"
	"github.com/aiproxer/aiproxer/internal/standardplugins/featurehost"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
)

// observerCompactionPlanes freezes the supplied observers, defaulting to one
// non-nil observer when none are supplied.
func observerCompactionPlanes(t *testing.T, observers ...compaction.Observer) aipfeature.FrozenPlaneSet {
	t.Helper()
	cs := aipfeature.NewContributionSet()
	if len(observers) == 0 {
		observers = []compaction.Observer{noopCompactionConsumer{}}
	}
	if err := aipfeature.Contribute(cs, aipfeature.PlaneCompactionObservers, "observer-only-feature", observers); err != nil {
		t.Fatalf("contribute observers: %v", err)
	}
	return cs.Freeze()
}

type noopCompactionConsumer struct{}

func (noopCompactionConsumer) OnCompaction(context.Context, compaction.Event) error { return nil }

// compactionContinuityRegistration is the enabled official feature row that
// binds the preserver-only consumer shape.
func compactionContinuityRegistration(t *testing.T) aipsdk.Registration {
	t.Helper()
	return aipsdk.Registration{
		ID:          "compaction-continuity",
		FactoryKind: "compaction-continuity",
		Kind:        aipsdk.PluginKindFeature,
		Enabled:     true,
		Config:      aipsdk.ConfigPayload{Node: mustYAMLNode(t, "extractor:\n  enabled: true\n  route: inherit\n")},
	}
}

func newPublicationProcess(t *testing.T) *featurehost.Runtime {
	t.Helper()
	sched := newTestScheduler(t)
	t.Cleanup(func() { _ = sched.Close() })
	rt, err := featurehost.NewProcess(context.Background(), featurehost.ProcessInput{
		Logger:         slog.Default(),
		ExtensionState: state.NewMem(nil),
		BackgroundAux:  sched,
	})
	if err != nil {
		t.Fatalf("NewProcess: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// TestCompileGeneration_PublishesCompactionDetectorOnlyForBoundConsumers proves
// that the generation publishes the process-owned detector on its core consumer
// port exactly when the merged planes bind a compaction consumer (#2551): no
// consumer means no detector work on the request path, while an observer-only or
// preserver-only generation keeps the same shared process instance.
func TestCompileGeneration_PublishesCompactionDetectorOnlyForBoundConsumers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		in         featurehost.GenerationInput
		wantPorted bool
	}{
		{name: "no consumers", in: featurehost.GenerationInput{}},
		{name: "nil observers only", in: featurehost.GenerationInput{Planes: observerCompactionPlanes(t, nil, nil)}},
		{name: "mixed observers", in: featurehost.GenerationInput{Planes: observerCompactionPlanes(t, nil, noopCompactionConsumer{})}, wantPorted: true},
		{
			name:       "observer only",
			in:         featurehost.GenerationInput{Planes: observerCompactionPlanes(t)},
			wantPorted: true,
		},
		{
			name:       "preserver only",
			in:         featurehost.GenerationInput{Registrations: []aipsdk.Registration{compactionContinuityRegistration(t)}},
			wantPorted: true,
		},
		{
			name: "observer and preserver",
			in: featurehost.GenerationInput{
				Planes:        observerCompactionPlanes(t),
				Registrations: []aipsdk.Registration{compactionContinuityRegistration(t)},
			},
			wantPorted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := newPublicationProcess(t)
			processDetector := rt.CompactionDetector()
			if processDetector == nil {
				t.Fatal("expected the process to own a compaction detector resource")
			}
			out, err := rt.CompileGeneration(context.Background(), tc.in)
			if err != nil {
				t.Fatalf("CompileGeneration: %v", err)
			}

			if !tc.wantPorted {
				if out.CorePorts.CompactionDetector != nil {
					t.Fatal("generation without a compaction consumer must not publish the detector port")
				}
				return
			}
			if out.CorePorts.CompactionDetector != processDetector {
				t.Fatal("enabled generation must publish the shared process-owned detector")
			}
		})
	}
}

// TestCompileGeneration_CompactionDetectorIdentityAcrossUnpublishedCandidate
// proves feature compilation alone cannot retire an observation epoch.
func TestCompileGeneration_CompactionDetectorIdentityAcrossUnpublishedCandidate(t *testing.T) {
	t.Parallel()

	rt := newPublicationProcess(t)
	ctx := context.Background()
	enabled := featurehost.GenerationInput{Planes: observerCompactionPlanes(t)}

	first, err := rt.CompileGeneration(ctx, enabled)
	if err != nil {
		t.Fatalf("CompileGeneration enabled #1: %v", err)
	}
	detector := first.CorePorts.CompactionDetector
	if detector == nil {
		t.Fatal("expected a published detector port for an enabled generation")
	}

	disabled, err := rt.CompileGeneration(ctx, featurehost.GenerationInput{})
	if err != nil {
		t.Fatalf("CompileGeneration disabled: %v", err)
	}
	if disabled.CorePorts.CompactionDetector != nil {
		t.Fatal("disabled generation must not publish the detector port")
	}
	if rt.CompactionDetector() != detector {
		t.Fatal("compiling a disabled generation must not replace the process-owned detector")
	}

	third, err := rt.CompileGeneration(ctx, enabled)
	if err != nil {
		t.Fatalf("CompileGeneration enabled #2: %v", err)
	}
	if third.CorePorts.CompactionDetector != detector {
		t.Fatal("unpublished disabled candidate must not change detector history")
	}
}

// TestCompileGeneration_FailedCandidateKeepsCompactionPublication proves a
// failed candidate neither publishes nor resets compaction detection state.
func TestCompileGeneration_FailedCandidateKeepsCompactionPublication(t *testing.T) {
	t.Parallel()

	rt := newPublicationProcess(t)
	detector := rt.CompactionDetector()
	_, err := rt.CompileGeneration(context.Background(), featurehost.GenerationInput{
		Planes:      observerCompactionPlanes(t),
		FaultInject: errors.New("candidate fault injected"),
	})
	if err == nil {
		t.Fatal("expected the injected candidate fault to fail the compile")
	}
	if rt.CompactionDetector() != detector {
		t.Fatal("failed candidate must not replace the process-owned detector")
	}
	peer, err := rt.CompileGeneration(context.Background(), featurehost.GenerationInput{Planes: observerCompactionPlanes(t)})
	if err != nil {
		t.Fatalf("CompileGeneration after failure: %v", err)
	}
	if peer.CorePorts.CompactionDetector != detector {
		t.Fatal("failed candidate must not reset the process-owned detector")
	}
}
