package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

type auxiliaryAuthorityProbe struct {
	collect func(context.Context, *aipapi.Call, prerequest.Meta, prerequest.Services) (prerequest.Decision, error)
}

func (auxiliaryAuthorityProbe) ID() string                        { return "aux-authority-probe" }
func (auxiliaryAuthorityProbe) Order() int                        { return 0 }
func (auxiliaryAuthorityProbe) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (p auxiliaryAuthorityProbe) Handle(ctx context.Context, call *aipapi.Call, meta prerequest.Meta, svc prerequest.Services) (prerequest.Decision, error) {
	return p.collect(ctx, call, meta, svc)
}

func TestAuxiliaryRequestPreservesParentReservationAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		childFails bool
		parent     string
	}{
		{"child and parent succeed", false, "success"},
		{"failed child then parent succeeds", true, "success"},
		{"successful child then parent denied", false, "deny"},
		{"successful child then parent canceled", false, "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, nil)
			provider := &settleRecordingRequestProvider{id: "request-quota"}
			conc := &recordingConcurrency{expiresIn: time.Hour, renewBefore: time.Minute}
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{Concurrency: conc, Slots: []authoritycoord.RequestSlot{{ID: provider.id, Class: authoritycoord.PriorityQuotaBudgetRate, Strength: authority.StrengthRequired, Provider: provider}}}
			ex.ConcurrencyAuxiliaryLeasePolicy = "inherit"
			ex.SnapshotGeneration = snapshotgen.NewPublisher()
			gen, err := ex.SnapshotGeneration.PublishExecutable(&snapshotgen.ExecutableGeneration{Version: "request-authority", RequestCoord: ex.RequestCoordinator})
			require.NoError(t, err)
			meter := &recordingMeter{}
			ex.MeteringRecorder = meter
			ex.SyntheticLocalPrincipal = true
			var childID string
			backend.openFn = func(ctx context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				sc, _ := scope.ScopeFromContext(ctx)
				if sc.Origin == scope.OriginInternal {
					childID = call.ID
					if tc.childFails {
						return nil, errors.New("child open failed")
					}
				}
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "ok"}, {Kind: aipapi.EventResponseFinished}}), nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			var childErr error
			var childRan bool
			var afterChildSettle, afterChildRelease, afterChildOccupancyRelease int32
			var afterChildRefs int64
			probe := auxiliaryAuthorityProbe{collect: func(ctx context.Context, call *aipapi.Call, _ prerequest.Meta, svc prerequest.Services) (prerequest.Decision, error) {
				childRan = true
				child := limitTestCall(aipapi.DeliveryModeStreaming)
				_, childErr = svc.Aux.Collect(ctx, auxiliary.Request{
					Call: child, Role: "compaction_continuity_extractor", SessionMode: auxiliary.SessionModeDetached,
					ParentTraceID: call.ID, ParentALegID: call.Session.ALegID,
				})
				afterChildSettle = provider.settleCalls.Load()
				afterChildRelease = provider.releaseCalls.Load()
				afterChildOccupancyRelease = conc.released.Load()
				afterChildRefs = gen.LiveRefs()
				switch tc.parent {
				case "deny":
					return prerequest.Deny("parent denied"), nil
				case "cancel":
					cancel()
					return prerequest.Allow(), context.Canceled
				default:
					return prerequest.Allow(), nil
				}
			}}
			ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{Aux: auxreq.NewClient(func() auxreq.ExecutorRunner { return ex }), FeaturePlanes: freezeBundle(testFeatureBundle{PreRequestHandlers: []prerequest.Handler{probe}})})
			call := limitTestCall(aipapi.DeliveryModeStreaming)
			stream, err := ex.Execute(ctx, call)
			if err == nil {
				_, err = aipapi.Collect(ctx, stream)
			}
			require.True(t, childRan)
			require.NotEmpty(t, childID)
			if tc.childFails {
				require.Error(t, childErr)
			} else {
				require.NoError(t, childErr)
			}
			require.Zero(t, afterChildSettle, "child must not settle parent")
			require.Zero(t, afterChildRelease, "child must not refund parent")
			require.Zero(t, afterChildOccupancyRelease, "child must not release inherited occupancy")
			require.EqualValues(t, 1, afterChildRefs, "only the parent's executable binding remains live")
			require.Zero(t, gen.LiveRefs(), "all bindings must drain at the parent terminal")
			require.EqualValues(t, 1, conc.admitCount.Load())
			require.EqualValues(t, 1, conc.released.Load())
			if tc.parent == "success" {
				require.NoError(t, err)
				require.EqualValues(t, 1, provider.settleCalls.Load())
				require.Zero(t, provider.releaseCalls.Load())
				facts, _ := provider.lastFacts.Load().([]metering.Fact)
				require.Len(t, facts, 1)
				require.Equal(t, call.ID, facts[0].Correlation.RequestID)
				require.Equal(t, scope.OriginClient, facts[0].Scope.Origin)
			} else {
				if tc.parent == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, aipapi.ErrPolicyDenied)
				}
				require.Zero(t, provider.settleCalls.Load())
				require.EqualValues(t, 1, provider.releaseCalls.Load())
			}
			var childIngress, childEgress, parentIngress, parentEgress int
			for _, f := range meter.Facts() {
				if f.Boundary != metering.BoundaryFrontendIngress && f.Boundary != metering.BoundaryFrontendEgress {
					continue
				}
				if f.Correlation.RequestID == childID {
					require.Equal(t, scope.OriginInternal, f.Scope.Origin)
					if f.Boundary == metering.BoundaryFrontendIngress {
						childIngress++
					} else {
						childEgress++
					}
				} else {
					require.Equal(t, call.ID, f.Correlation.RequestID)
					require.Equal(t, scope.OriginClient, f.Scope.Origin)
					if f.Boundary == metering.BoundaryFrontendIngress {
						parentIngress++
					} else {
						parentEgress++
					}
				}
			}
			require.Equal(t, 1, parentIngress)
			require.Equal(t, 1, childIngress)
			if tc.childFails {
				require.Zero(t, childEgress)
			} else {
				require.Equal(t, 1, childEgress)
			}
			if tc.parent == "success" {
				require.Equal(t, 1, parentEgress)
			} else {
				require.Zero(t, parentEgress)
			}
		})
	}
}
