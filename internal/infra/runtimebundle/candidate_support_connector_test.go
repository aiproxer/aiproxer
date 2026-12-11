package runtimebundle

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCandidateAdmission_ConnectorResolvesOncePerPhase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                        string
		replay, reject, failProjection, strictCount bool
	}{
		{name: "strict count rejects before provider I/O", strictCount: true},
		{name: "reject without replay", reject: true},
		{name: "reject with replay", replay: true, reject: true},
		{name: "project with frozen caps", replay: true},
		{name: "project with profile fallback", replay: true, failProjection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var phase, postHookSamples atomic.Int32
			fixture := newConnectorSessionFixtureWithProfile(t, "connector", func(_ context.Context, _ *backendpluginv1.ResolveProfileRequest) (*backendpluginv1.ResolveProfileResponse, error) {
				final := phase.Load() == 2 && postHookSamples.Add(1) > 1
				if final && tc.failProjection {
					return nil, status.Error(codes.Unavailable, "profile unavailable")
				}
				p := backendplugin.ResolvedProfile{
					Capabilities: backendplugin.CapabilitySummary{
						Streaming: true, Tools: phase.Load() < 2 || !tc.reject, OrderedItems: final,
					},
					ReasoningReplaySupported: tc.replay,
				}
				return &backendpluginv1.ResolveProfileResponse{Profile: backendplugin.ResolvedProfileToProto(p)}, nil
			})
			var initialRPCs, postHookStart int64
			boundary := admissionBoundaryProbe{
				beforeAdmission: func() {
					initialRPCs = fixture.server.count()
					phase.Store(1)
				},
				requestHook: func(call *aipapi.Call) {
					postHookStart = fixture.server.count()
					phase.Store(2)
					call.Tools = append(call.Tools, aipapi.ToolDef{Name: "post-hook-tool"})
				},
			}
			planes := feature.NewContributionSet()
			if err := planes.BindAttemptTransforms(boundary.ID(), []request.AttemptTransform{boundary}); err != nil {
				t.Fatal(err)
			}
			bus := hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{boundary}})
			ex := runtime.TestExecutor()
			var err error
			ex.Store, err = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			testkit.WireConformanceExecutorSecureSession(t, ex)
			ex.Bus = bus
			ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{FeaturePlanes: planes.Freeze()})
			be := fixture.backend
			var opens atomic.Int32
			var openedAsItems atomic.Bool
			var beforeOpen atomic.Int64
			be.Open = func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				openedAsItems.Store(call.HasItemAuthority())
				beforeOpen.Store(fixture.server.count())
				opens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "ok"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			}
			ex.Backends = map[string]execbackend.Backend{fixture.instance: be}
			ex.CapsResolver = backendSupportResolver(ex.Backends)

			call := &aipapi.Call{
				Route: aipapi.RouteIntent{Selector: "connector:native"},
				Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
			}
			ctx := t.Context()
			if tc.strictCount {
				ctx = capabilities.WithStrictCacheControl(ctx)
				call.Route.Selector = "[max_context=1000]connector:native"
				ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
				if err != nil {
					t.Fatal(err)
				}
				call.SemanticExtensions = []aipapi.SemanticExtension{ext}
				ex.Preflight = accountingpreflight.NewChecker(nil, accountingpreflight.Config{Enabled: true})
			}
			beforeExecute := fixture.server.count()
			stream, err := ex.Execute(ctx, call)
			if stream != nil {
				_, err = aipapi.Collect(ctx, stream)
				_ = stream.Close()
			}
			if tc.strictCount {
				if err == nil || opens.Load() != 0 || phase.Load() != 1 {
					t.Fatalf("strict cache rejection did not stop before hooks and open: error=%v opens=%d phase=%d", err, opens.Load(), phase.Load())
				}
				if got := initialRPCs - beforeExecute; got != 1 {
					t.Errorf("strict count-target profile RPCs = %d, want 1", got)
				}
				return
			}
			if tc.reject {
				if err == nil || opens.Load() != 0 {
					t.Fatalf("post-hook tools must be rejected before open: error=%v opens=%d", err, opens.Load())
				}
			} else if err != nil || opens.Load() != 1 || openedAsItems.Load() {
				t.Fatalf("expected one open using approved message authority: error=%v opens=%d itemAuthority=%v", err, opens.Load(), openedAsItems.Load())
			}
			if phase.Load() != 2 {
				t.Fatalf("did not reach request hook (phase %d): %v", phase.Load(), err)
			}
			if got := postHookStart - initialRPCs; got != 1 {
				t.Errorf("initial admission profile RPCs = %d, want 1", got)
			}
			end, want := beforeOpen.Load(), int64(2)
			if tc.reject {
				end, want = fixture.server.count(), 1
			}
			if got := end - postHookStart; got != want {
				t.Errorf("admission and projection profile RPCs after the hook = %d, want %d", got, want)
			}
		})
	}
}

type admissionBoundaryProbe struct {
	beforeAdmission func()
	requestHook     func(*aipapi.Call)
}

func (admissionBoundaryProbe) ID() string                        { return "admission-boundary-probe" }
func (admissionBoundaryProbe) Order() int                        { return 0 }
func (admissionBoundaryProbe) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func (p admissionBoundaryProbe) HandleAttempt(context.Context, *aipapi.Call, request.AttemptMeta, request.Services) (request.AttemptDecision, error) {
	p.beforeAdmission()
	return request.AttemptDecision{Kind: request.AttemptContinue}, nil
}

func (p admissionBoundaryProbe) HandleRequestParts(_ context.Context, call *aipapi.Call, _ sdkhooks.PartMeta) error {
	p.requestHook(call)
	return nil
}

func TestConnectorSupport_AlternatingProfilesAndFallback(t *testing.T) {
	t.Parallel()
	for _, replayGate := range []bool{false, true} {
		t.Run("replay="+strconv.FormatBool(replayGate), func(t *testing.T) {
			var sample atomic.Int32
			fixture := newConnectorSessionFixtureWithProfile(t, "connector", func(ctx context.Context, req *backendpluginv1.ResolveProfileRequest) (*backendpluginv1.ResolveProfileResponse, error) {
				p := backendplugin.ResolvedProfile{Capabilities: backendplugin.CapabilitySummary{Streaming: true}}
				dialect := "configured"
				switch {
				case req.ModelId == nil:
					p.ReasoningReplaySupported = replayGate
				case req.GetModelId() != "native":
					return nil, status.Error(codes.InvalidArgument, "unexpected model")
				default:
					if _, ok := ctx.Deadline(); !ok {
						return nil, status.Error(codes.InvalidArgument, "missing deadline")
					}
					switch sample.Add(1) {
					case 1:
						p.Capabilities.Tools = true
						p.ReasoningReplaySupported = true
						dialect = "first"
					case 2:
						p.Capabilities.Vision = true
						dialect = "second"
					default:
						return nil, status.Error(codes.Unavailable, "profile unavailable")
					}
				}
				p.DialectSupport.ItemDialects = []backendplugin.DialectRequirementDTO{{Kind: "item", Dialect: dialect}}
				return &backendpluginv1.ResolveProfileResponse{Profile: backendplugin.ResolvedProfileToProto(p)}, nil
			})
			r := backendSupportResolver{fixture.instance: fixture.backend}
			c := routing.AttemptCandidate{Primary: routing.Primary{Backend: fixture.instance, Model: "native"}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			check := func(model, dialect string, caps aipapi.BackendCaps, replay bool) {
				t.Helper()
				c.Primary.Model = model
				before := fixture.server.count()
				got := r.DescribeSupport(ctx, c, aipapi.Call{})
				wantDialects := []aipapi.DialectRequirement{{Kind: "item", Dialect: dialect}}
				if !maps.Equal(got.Caps, caps) || !slices.Equal(got.Dialect.ItemDialects, wantDialects) ||
					slices.Contains(got.Replay.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) != replay ||
					slices.Contains(got.Dialect.ReasoningDialects, aipapi.DialectRequirement{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)}) != replay {
					t.Errorf("support = %+v; want caps %v, item dialect %q, replay %v", got, caps, dialect, replay)
				}
				if n := fixture.server.count() - before; n != 1 {
					t.Errorf("profile RPCs = %d, want 1", n)
				}
				delete(got.Caps, aipapi.CapabilityStreaming)
				if len(got.Dialect.ItemDialects) > 0 {
					got.Dialect.ItemDialects[0].Dialect = "mutated"
				}
			}
			check("native", "first", aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools), replayGate)
			check("native", "second", aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityVision), false)
			check("native", "configured", aipapi.NewBackendCaps(aipapi.CapabilityStreaming), false)
			check("native", "configured", aipapi.NewBackendCaps(aipapi.CapabilityStreaming), false)
			check("", "configured", aipapi.NewBackendCaps(aipapi.CapabilityStreaming), replayGate)

			c.Primary.Model = "native"
			before := fixture.server.count()
			replay, dialect := execbackend.EffectiveReplayDialectSupport(ctx, fixture.backend, aipapi.Call{}, c)
			wantDialects := []aipapi.DialectRequirement{{Kind: "item", Dialect: "configured"}}
			if len(replay.Dialects) != 0 || !slices.Equal(dialect.ItemDialects, wantDialects) {
				t.Errorf("projection fallback: replay=%+v dialect=%+v", replay, dialect)
			}
			if got := fixture.server.count() - before; got != 1 {
				t.Errorf("projection fallback profile RPCs = %d, want 1", got)
			}
		})
	}
}
