package runtimebundle

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestCompileCandidate_CompactionDetectorPortRequiresBoundConsumer proves the
// compiled candidate publishes the process-owned compaction detector to the
// executor only when the merged request plane binds a compaction consumer
// (#2551). Without one, the executor port stays nil, so the request path does
// no detection work; the process still owns the detector resource for a later
// enabled generation.
func TestCompileCandidate_CompactionDetectorPortRequiresBoundConsumer(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ps := newCompactionPortTestProcess(t)
	processDetector := ps.StandardFeatures.CompactionDetector()
	require.NotNil(t, processDetector, "process must own the compaction detector resource")

	// Planes that carry a non-compaction contribution exercise the prebuilt
	// plane path with no compaction consumer.
	nonConsumerPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(nonConsumerPlanes, aipfeature.PlaneToolCallFinalizationMaxArgsBytes, "non-consumer", 4096))
	observerPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(observerPlanes, aipfeature.PlaneCompactionObservers, "observer-only", []compaction.Observer{parityCompactionObs{id: "obs-1"}}))
	nilObserverPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(nilObserverPlanes, aipfeature.PlaneCompactionObservers, "nil-observers", []compaction.Observer{nil, nil}))
	mixedObserverPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(mixedObserverPlanes, aipfeature.PlaneCompactionObservers, "mixed-observers", []compaction.Observer{nil, parityCompactionObs{id: "obs-1"}}))
	preserverPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(preserverPlanes, aipfeature.PlaneCompactionPreservers, "preserver-only", []compaction.Preserver{parityCompactionPreserver{id: "pres-1"}}))

	cases := []struct {
		name       string
		opts       *BuildOptions
		wantPorted bool
	}{
		{name: "process surface without consumers", opts: nil},
		{name: "prebuilt planes without consumers", opts: &BuildOptions{FeaturePlanes: nonConsumerPlanes.Freeze()}},
		{name: "nil observers only", opts: &BuildOptions{FeaturePlanes: nilObserverPlanes.Freeze()}},
		{name: "mixed observers", opts: &BuildOptions{FeaturePlanes: mixedObserverPlanes.Freeze()}, wantPorted: true},
		{name: "observer only", opts: &BuildOptions{FeaturePlanes: observerPlanes.Freeze()}, wantPorted: true},
		{name: "preserver only", opts: &BuildOptions{FeaturePlanes: preserverPlanes.Freeze()}, wantPorted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Candidate compilation and publication are per-case; the process
			// (and its detector) is shared across them.
			cand, err := compileCandidate(ctx, GenerationCompileInput{Process: ps, CandidateOpts: tc.opts})
			require.NoError(t, err)
			t.Cleanup(func() { _ = cand.Close() })

			port := cand.execution.executor.CompactionDetector
			if !tc.wantPorted {
				require.Nil(t, port, "no bound compaction consumer must publish no detector port")
				return
			}
			require.Equal(t, processDetector, port, "enabled candidate must publish the shared process-owned detector")
		})
	}
	require.Equal(t, processDetector, ps.StandardFeatures.CompactionDetector(), "compilation must not replace the process-owned detector")
}

// TestCompileCandidate_DisabledCandidateLeavesPinnedGenerationDetecting proves a
// disabled candidate does not disturb an already-published enabled generation:
// the older executor keeps its detector port because publication froze it.
func TestCompileCandidate_DisabledCandidateLeavesPinnedGenerationDetecting(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ps := newCompactionPortTestProcess(t)
	observerPlanes := aipfeature.NewContributionSet()
	require.NoError(t, aipfeature.Contribute(observerPlanes, aipfeature.PlaneCompactionObservers, "observer-only", []compaction.Observer{parityCompactionObs{id: "obs-1"}}))

	enabled, err := compileCandidate(ctx, GenerationCompileInput{Process: ps, CandidateOpts: &BuildOptions{FeaturePlanes: observerPlanes.Freeze()}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = enabled.Close() })
	detector := ps.StandardFeatures.CompactionDetector()
	require.Equal(t, detector, enabled.execution.executor.CompactionDetector)

	disabled, err := compileCandidate(ctx, GenerationCompileInput{Process: ps})
	require.NoError(t, err)
	t.Cleanup(func() { _ = disabled.Close() })
	require.Nil(t, disabled.execution.executor.CompactionDetector, "disabled candidate must publish no detector port")
	require.Equal(t, detector, enabled.execution.executor.CompactionDetector, "pinned enabled generation must keep detecting")
}

// TestCompileGeneration_ConfiguredConsumerGatesCompactionDetectorPort proves the
// configuration path (feature registration -> generation -> candidate) applies
// the same authority: the disabled official feature row publishes no detector
// port, the enabled row publishes the shared process instance.
func TestCompileGeneration_ConfiguredConsumerGatesCompactionDetectorPort(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ps := newCompactionPortTestProcess(t)
	processDetector := ps.StandardFeatures.CompactionDetector()

	for _, enabled := range []bool{false, true} {
		cfg := *ps.cfg
		cfg.Plugins.Features = []config.PluginConfig{{
			ID:      "compaction-continuity",
			Enabled: enabled,
			Config:  compactionContinuityConfigNode(t),
		}}
		compiled, _, err := compileGenerationCandidate(ctx, GenerationCompileInput{Process: ps, Candidate: &cfg}, true)
		require.NoError(t, err)
		t.Cleanup(func() { _ = compiled.cand.Close() })

		port := compiled.cand.execution.executor.CompactionDetector
		if enabled {
			require.Equal(t, processDetector, port, "enabled configured consumer must publish the shared detector")
			continue
		}
		require.Nil(t, port, "disabled official feature row must publish no detector port")
	}
}

func compactionContinuityConfigNode(t *testing.T) yaml.Node {
	t.Helper()
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("extractor:\n  enabled: true\n  route: inherit\n"), &doc))
	require.NotEmpty(t, doc.Content)
	return *doc.Content[0]
}

// TestCompileCandidate_CompactionDetectorInjectionCannotBypassGate proves the
// existing process-owned publication boundary also applies to direct options.
func TestCompileCandidate_CompactionDetectorInjectionCannotBypassGate(t *testing.T) {
	t.Parallel()

	ps := newCompactionPortTestProcess(t)
	injected := &parityCompactionDetector{}
	cand, err := compileCandidate(context.Background(), GenerationCompileInput{
		Process:       ps,
		CandidateOpts: &BuildOptions{CorePorts: runtime.CorePorts{CompactionDetector: injected}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cand.Close() })

	require.Nil(t, cand.execution.executor.CompactionDetector)
}

// parityCompactionDetector is a caller-supplied detector port used to prove
// injection is preserved.
type parityCompactionDetector struct{}

func (*parityCompactionDetector) PreviewRequest(compaction.PreservationMeta, aipapi.Call) compaction.RequestPreview {
	return compaction.RequestPreview{Kind: compaction.PreviewNone}
}

func (*parityCompactionDetector) RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event {
	return nil
}

func (*parityCompactionDetector) PreviewResponse(compaction.PreservationMeta, aipapi.Event) compaction.ResponsePreview {
	return compaction.ResponsePreview{Kind: compaction.PreviewNone}
}

func (*parityCompactionDetector) ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event {
	return nil
}

func newCompactionPortTestProcess(t *testing.T) *ProcessServices {
	t.Helper()
	cfg := &config.Config{
		Server:     config.ServerConfig{Address: "127.0.0.1:0"},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins:    config.PluginsConfig{Backends: []config.PluginConfig{{ID: "openai-responses", Enabled: false}}},
	}
	require.NoError(t, config.Validate(cfg))
	reg := pluginreg.NewRegistry()
	require.NoError(t, standardplugins.InstallStandardBundleOn(reg, standardplugins.UpstreamAPIKeys{}))
	ps, err := NewProcessServices(context.Background(), ProcessServicesInput{
		Cfg:  cfg,
		Log:  testkit.DiscardLogger(),
		Opts: &BuildOptions{PluginRegistry: reg},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	if ps.StandardFeatures == nil {
		t.Fatal("expected standard features on the process")
	}
	return ps
}
