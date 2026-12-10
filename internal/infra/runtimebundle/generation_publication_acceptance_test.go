package runtimebundle

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerationDiagnosticAcceptance_CommitAndResolutionPreserveReceipt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deferred   bool
		priorPanic bool
	}{
		{name: "direct"},
		{name: "resolved", deferred: true},
		{name: "prior_diagnostic_panic", deferred: true, priorPanic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var manager *runtimehost.Manager
			var candidate *runtimehost.Generation
			var accepts, resolves, commits, releases, priorCalls, diagnostics, starts int
			var operationID string
			bundle := backendTestPlane("x")
			bundle.ledger = NewResourceLedger()
			bundle.ledger.AddAction("published-work", PhasePublish, func(context.Context) error {
				starts++
				return nil
			}, nil)
			receipt := func(outcome runtimehost.PublicationOutcome) runtimehost.PublicationReceipt {
				return runtimehost.PublicationReceipt{
					Outcome: outcome,
					Commit: func(plane runtimehost.PublishedRequestPlane) func() {
						assert.Nil(t, manager.Active(), "projection commits before swap")
						assert.Same(t, bundle, plane)
						commits++
						return func() {
							assert.Same(t, candidate, manager.Active(), "projection guard spans swap")
							releases++
						}
					},
					AfterCommit: func() {
						assert.Same(t, candidate, manager.Active())
						assert.Equal(t, 1, releases, "diagnostics run outside projection guard")
						priorCalls++
						if tc.priorPanic {
							panic("prior diagnostic failure")
						}
					},
				}
			}
			authority := diagnosticAcceptanceProbe{
				accept: func(_ context.Context, req runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error) {
					accepts++
					operationID = req.OperationID
					assert.NotEmpty(t, operationID)
					assert.Same(t, bundle, req.Plane)
					if tc.deferred {
						return receipt(runtimehost.PublicationUnknown), errors.New("lost acknowledgement")
					}
					return receipt(runtimehost.PublicationCommitted), errors.New("committed despite acknowledgement error")
				},
				resolve: func(_ context.Context, op string) (runtimehost.PublicationReceipt, error) {
					resolves++
					assert.Equal(t, operationID, op, "resolve original operation, never replay Accept")
					if resolves == 1 {
						return receipt(runtimehost.PublicationUnknown), nil
					}
					return receipt(runtimehost.PublicationCommitted), errors.New("committed despite resolution error")
				},
			}
			manager = runtimehost.NewGuardedManager(8, nil, generationDiagnosticAcceptance{
				acceptance: authority,
				observe: func(planes feature.FrozenPlaneSet) {
					diagnostics++
					assert.True(t, planes.IsZero(), "absent feature still observes publication")
					assert.Same(t, candidate, manager.Active(), "diagnostic observes actual committed plane")
					assert.Equal(t, 1, starts, "published work survives diagnostics")
					assert.Equal(t, 1, priorCalls, "preserve prior receipt diagnostic, even its panic")
				},
			})
			t.Cleanup(func() { require.NoError(t, manager.ShutdownDetached(context.Background())) })
			candidate = manager.PrepareRequestPlane("candidate", bundle)
			err := manager.PublishContext(t.Context(), candidate)
			if tc.deferred {
				require.ErrorIs(t, err, runtimehost.ErrPublicationUnknown)
				require.ErrorIs(t, manager.ResolvePublication(t.Context()), runtimehost.ErrPublicationUnknown)
				assert.Nil(t, manager.Active())
				assert.Zero(t, commits)
				assert.Zero(t, starts)
				assert.Zero(t, priorCalls)
				assert.Zero(t, diagnostics, "unknown is not committed")
				err = manager.ResolvePublication(t.Context())
			}
			require.NoError(t, err)
			require.NoError(t, manager.ResolvePublication(t.Context()))
			require.ErrorIs(t, manager.PublishContext(t.Context(), candidate), runtimehost.ErrAlreadyPublished)
			assert.Equal(t, 1, accepts)
			assert.Equal(t, 1, commits)
			assert.Equal(t, 1, releases)
			assert.Equal(t, 1, priorCalls)
			assert.Equal(t, 1, starts)
			assert.Equal(t, 1, diagnostics, "one post-swap diagnostic, no retry")
		})
	}
}

func TestGenerationPublished_StartupUsesDurableAcceptance(t *testing.T) {
	for _, mode := range []string{"committed", "resolved", "rolled_back", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			probe := &backendRepoProbe{Repository: backendTestStore(t)}
			probe.lostAck.Store(mode == "resolved" || mode == "unknown")
			probe.unknownResolution.Store(mode == "unknown")
			probe.failed.Store(mode == "rolled_back")
			var diagnostics int
			process := &ProcessServices{
				sharedMutable: &sharedMutableRuntime{},
				opts: &BuildOptions{Production: ProductionOptions{
					OnGenerationPublished: func(planes feature.FrozenPlaneSet) {
						diagnostics++
						assert.True(t, planes.IsZero())
					},
				}},
			}
			runtime, err := newBackendRuntime(t.Context(), probe, &process.sharedMutable.backendAdmin, nil, &config.BackendOverridesConfig{Scope: "inference", InstanceID: "a"})
			require.NoError(t, err)
			process.backendRuntime = runtime
			t.Cleanup(func() { require.NoError(t, runtime.Close()) })
			manager, generation, err := publishStartupGenerationOp(t.Context(), initialPublishInput{Process: process, Bundle: backendTestPlane("x")})
			if mode == "rolled_back" || mode == "unknown" {
				if mode == "unknown" {
					require.ErrorIs(t, err, runtimehost.ErrPublicationUnknown)
				} else {
					require.ErrorIs(t, err, runtimehost.ErrPublicationUnavailable)
				}
				assert.Nil(t, manager)
				assert.Nil(t, generation)
				assert.Nil(t, runtime.done, "failed startup cannot activate worker")
				assert.Zero(t, diagnostics, "failed startup never emits successful-publication diagnostics")
			} else {
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, manager.ShutdownDetached(context.Background())) })
				require.NotNil(t, runtime.done, "committed startup retains existing worker activation")
				require.NoError(t, runtime.Close())
				require.NoError(t, manager.ResolvePublication(t.Context()))
				assert.Same(t, generation, manager.Active())
				assert.Equal(t, int64(1), generation.ID())
				assert.Equal(t, int64(1), runtime.state.Fence.InventoryRevision, "durable projection survives diagnostic decoration")
				assert.Equal(t, 1, diagnostics)
			}
			assert.EqualValues(t, 1, probe.accepts.Load(), "durable authority selected once, with no local fallback or Accept replay")
		})
	}
}

type diagnosticAcceptanceProbe struct {
	accept  func(context.Context, runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error)
	resolve func(context.Context, string) (runtimehost.PublicationReceipt, error)
}

func (p diagnosticAcceptanceProbe) Accept(ctx context.Context, req runtimehost.PublicationRequest) (runtimehost.PublicationReceipt, error) {
	return p.accept(ctx, req)
}

func (p diagnosticAcceptanceProbe) Resolve(ctx context.Context, op string) (runtimehost.PublicationReceipt, error) {
	return p.resolve(ctx, op)
}
