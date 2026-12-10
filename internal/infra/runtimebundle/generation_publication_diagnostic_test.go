package runtimebundle

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerationPublished_DiagnosticPanicPreservesLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		faultOn int32
	}{
		{"startup", 1},
		{"committed_reload", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fault = "test diagnostic fault"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var logs bytes.Buffer
			var callbacks atomic.Int32
			process := &ProcessServices{
				Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
				opts: &BuildOptions{Production: ProductionOptions{
					OnGenerationPublished: func(feature.FrozenPlaneSet) {
						if callbacks.Add(1) == tc.faultOn {
							panic(fault)
						}
					},
				}},
			}
			var starts, closes [2]atomic.Int32
			closed := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			bundle := func(i int, body string) *GenerationBundle {
				ledger := NewResourceLedger()
				ledger.AddAction("published-work", PhasePublish, func(context.Context) error {
					starts[i].Add(1)
					return nil
				}, nil)
				ledger.AddClose("generation-resource", PhaseClose, func() error {
					closes[i].Add(1)
					close(closed[i])
					return nil
				})
				t.Cleanup(func() { require.NoError(t, ledger.Close(context.Background())) })
				return &GenerationBundle{
					ledger: ledger,
					publication: generationHTTPPublication{handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_, _ = w.Write([]byte(body))
					})},
				}
			}
			initial, next := bundle(0, "startup"), bundle(1, "reload")
			var manager *runtimehost.Manager
			var old *runtimehost.Generation
			require.NotPanics(t, func() {
				var err error
				manager, old, err = publishStartupGenerationOp(ctx, initialPublishInput{Process: process, Bundle: initial})
				require.NoError(t, err)
			}, "a diagnostic must not unwind startup publication")
			t.Cleanup(func() { require.NoError(t, manager.ShutdownDetached(context.Background())) })
			require.EqualValues(t, 1, starts[0].Load(), "startup published work")
			lease, ok := manager.Acquire()
			require.True(t, ok)
			defer lease.Release()
			response := httptest.NewRecorder()
			lease.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			require.Equal(t, "startup", response.Body.String())

			effective := &config.EffectiveConfig{Config: &config.Config{}, Identity: config.EffectiveIdentity{
				PublicFingerprint: "reload", PrivateDigest: [32]byte{1},
			}}
			coordinator, err := runtimehost.NewCoordinator(runtimehost.CoordinatorDeps{
				Manager: manager, Source: diagnosticReloadSource{},
				Loader: runtimehost.FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
					return effective, nil
				}),
				Compile: runtimehost.FuncCompiler(func(context.Context, *config.Config, map[string]int) (runtimehost.PublishedRequestPlane, error) {
					return next, nil
				}),
			})
			require.NoError(t, err)
			t.Cleanup(func() {
				coordinator.BeginShutdown()
				require.NoError(t, coordinator.WaitForIdle(context.Background()))
			})
			result := coordinator.Reload(ctx, sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
			assert.Equal(t, sdkreload.ResultPublished, result.Category)
			assert.EqualValues(t, 2, coordinator.Status().ActiveGeneration)
			assert.EqualValues(t, 2, callbacks.Load(), "each actual commit observes once, without retry")
			assert.EqualValues(t, 1, starts[1].Load(), "committed reload published work must not be skipped")
			assert.NotEqual(t, runtimehost.GenActive, old.Lifecycle(), "previous generation must enter retirement")
			assert.Contains(t, manager.SnapshotRetained(), old, "pinned previous resources stay owned by retirement")
			assert.Zero(t, closes[0].Load(), "pinned generation cannot close yet")
			lease.Release()
			select {
			case <-closed[0]:
			case <-ctx.Done():
				t.Fatal("releasing the prior lease must finish automatic resource retirement")
			}
			assert.EqualValues(t, 1, closes[0].Load(), "previous resource finally closes exactly once")
			assert.Zero(t, closes[1].Load(), "new active resources remain intact")
			current, ok := manager.Acquire()
			require.True(t, ok)
			defer current.Release()
			response = httptest.NewRecorder()
			current.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			assert.Equal(t, "reload", response.Body.String())
			assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte(`"operation":"generation_published_diagnostic"`)), "one content-free diagnostic failure report")
			assert.NotContains(t, logs.String(), fault)
			assert.NotContains(t, logs.String(), "panic_stack")
		})
	}
}

type diagnosticReloadSource struct{}

func (diagnosticReloadSource) AbsolutePath() string { return "/diagnostic-test.yaml" }

func (diagnosticReloadSource) ReadStable(context.Context, *configsource.ActiveSourceVersion) (configsource.SourceSnapshot, configsource.AtomicResult, error) {
	return configsource.SourceSnapshot{
		Bytes: []byte("diagnostic fixture"), PrivateDigest: [32]byte{1},
		HandleIdentity: configsource.FileIdentity{Platform: "windows", Scheme: "win-fileid"},
	}, configsource.AtomicEligible, nil
}

func TestGenerationDiagnosticAcceptance_NilInnerResolve(t *testing.T) {
	t.Parallel()
	receipt, err := (generationDiagnosticAcceptance{}).Resolve(t.Context(), "operation")
	require.NoError(t, err)
	require.Equal(t, runtimehost.PublicationRolledBack, receipt.Outcome)
}
