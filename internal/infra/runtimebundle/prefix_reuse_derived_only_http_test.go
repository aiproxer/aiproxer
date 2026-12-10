package runtimebundle_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/stretchr/testify/require"
)

// A feature-on generation (compaction-continuity bound, so the strict
// decoder-resume gate rejects the composition) must still construct the
// scoped store through the real generation compile path, publish derived
// values on turn 1, and reuse them post-decode on turn 2 — while wire
// decoder resume provably never occurs.
func TestPrefixReuseHTTP_FeatureOnPublishesDerivedWithoutWireResume(t *testing.T) {
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
		f.cfg.Observability.Metrics.Enabled = true
		f.cfg.Observability.Metrics.Path = "/metrics"
		f.cfg.Plugins.Features = append(f.cfg.Plugins.Features, config.PluginConfig{
			ID: "compaction-continuity", Enabled: true,
		})
	})
	require.NotNil(t, f.prefix.Store, "feature-on generation must construct the scoped store")
	require.NotNil(t, f.prefix.Bind, "feature-on generation must yield a binding")

	one := f.post(t, prefixHTTPSeed, nil)
	require.Equal(t, 200, one.Code, "seed turn: HTTP=%d body=%s", one.Code, one.Body.String())
	require.Equal(t, 1, f.prefix.Store.Stats().Entries, "seed turn must publish its decoded+derived candidate")

	two := f.post(t, prefixHTTPResume, one.Header())
	require.Equal(t, 200, two.Code, "resume turn: HTTP=%d body=%s", two.Code, two.Body.String())
	require.Len(t, f.calls, 2, "both turns must execute through the backend")
	// The second turn decoded the complete current history cold: no wire
	// prefix was projected away.
	require.Equal(t, []string{"original", "answer", "next"}, compactCallContents(t, f.calls[1]))

	stats := f.prefix.Store.Stats()
	require.Equal(t, 1, stats.Entries, "turn 2 must publish its extension entry: %+v", stats)
	require.Zero(t, stats.VerifiedResumes, "wire decoder resume must never occur for feature-on composition: %+v", stats)
	require.Zero(t, stats.VerifiedItems, "no verified wire prefix may be projected: %+v", stats)
	require.Zero(t, prefixDecisions(t, f.ps.Metrics.Registry)["verified_resume"],
		"decision counters must show no verified wire resume")
}
