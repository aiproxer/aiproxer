package runtimebundle_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/plugins/features/partsnoop"
	"github.com/aiproxer/aiproxer/internal/plugins/features/toolreactornoop"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	aipplugin "github.com/aiproxer/aiproxer/pkg/aipsdk/plugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
	"gopkg.in/yaml.v3"
)

func TestCompileGeneration_ValidationRejectsAfterMountBeforeTransfer(t *testing.T) {
	t.Parallel()
	ps := newProcessForGeneration(t)
	mounted, called := false, false
	rejection := errors.New("selected-egress incompatible")
	err := ps.FactoryCatalog.RegisterFeature("generation-validation", func(yaml.Node) (feature.FeatureBundle, error) {
		b := feature.BundleFromPlanes(feature.FrozenPlaneSet{}, nil)
		b.ValidateGeneration = func(feature.GenerationView) error {
			called = true
			if !mounted {
				t.Error("validation ran before HTTP binding")
			}
			return rejection
		}
		return b, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := stubCandidateConfig(t, "validation-backend", "still serving", "validation-backend:stub-default", nil)
	cfg.Plugins.Features = []config.PluginConfig{{ID: "generation-validation", Enabled: true}}
	gen, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{
		Process: ps, Candidate: cfg,
		Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in stdhttp.StandardHTTPInput) (http.Handler, error) {
			mounted = true
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		},
	})
	if gen != nil {
		_ = gen.Close()
	}
	if !called || !errors.Is(err, rejection) {
		t.Fatalf("unvalidated candidate escaped: called=%v err=%v", called, err)
	}
}

func TestRealResponseNoops_CertifyExactToolOutputPreservation(t *testing.T) {
	t.Parallel()
	part := partsnoop.NewResponsePartHook()
	reactor := toolreactornoop.NewToolReactor()
	for _, p := range []any{part, reactor} {
		declaration, ok := p.(interface{ PreservesToolOutput() bool })
		if !ok || !declaration.PreservesToolOutput() {
			t.Errorf("%T lacks response preservation proof", p)
		}
	}
	for _, event := range []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "ordinary"},
		{Kind: aipapi.EventReasoningDelta, Delta: "not a tool"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call", ToolName: "safe"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call", ToolName: "safe", Delta: "{}"},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call", ToolName: "safe"},
		{Kind: aipapi.EventResponseFinished},
	} {
		original := event
		if err := part.HandleEvent(t.Context(), &event, hooks.PartMeta{}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(event, original) {
			t.Fatal("parts-noop mutated canonical event")
		}
	}
	for _, kind := range []aipapi.ToolEventKind{aipapi.ToolEventStarted, aipapi.ToolEventArgsDelta, aipapi.ToolEventFinished} {
		te := aipapi.ToolEvent{Kind: kind, ToolCallID: "call", ToolName: "safe", ArgsDelta: "{}"}
		decision, out, err := reactor.HandleToolEvent(t.Context(), te, hooks.ToolMeta{})
		if err != nil || decision != hooks.ToolPass || !reflect.DeepEqual(out, te) {
			t.Fatalf("reactor changed tool: %v %+v %v", decision, out, err)
		}
	}
}

type egressDeclaration bool

func (d egressDeclaration) PreservesToolOutput() bool { return bool(d) }

type unknownResponseHook struct{}

func (unknownResponseHook) ID() string                     { return "request-noop-only" }
func (unknownResponseHook) Order() int                     { return 7 }
func (unknownResponseHook) FailureMode() hooks.FailureMode { return hooks.FailOpen }
func (unknownResponseHook) NativeRequestNoop()             {}
func (unknownResponseHook) HandleEvent(context.Context, *aipapi.Event, hooks.PartMeta) error {
	return nil
}

type panicOutputDeclaration struct{ unknownResponseHook }

func (panicOutputDeclaration) PreservesToolOutput() bool { panic("unexpected declaration work") }

type unknownGate struct{}

func (unknownGate) ID() string                     { return "replacement-gate" }
func (unknownGate) Order() int                     { return 8 }
func (unknownGate) FailureMode() hooks.FailureMode { return hooks.FailOpen }
func (unknownGate) Handle(context.Context, completion.Meta, completion.Buffered, completion.Services) (completion.Outcome, error) {
	return completion.Outcome{}, nil
}

type unknownPreserver struct{}

func (unknownPreserver) ID() string { return "release-preserver" }
func (unknownPreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (unknownPreserver) RequestOpened(context.Context, aipapi.Call, []compaction.Event, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (unknownPreserver) BeforeResponseRelease(context.Context, *aipapi.Event, compaction.ResponsePreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func requireOutputPreservation(view feature.GenerationView) error {
	for _, p := range view.Participants() {
		switch p.Surface {
		case "tool_reactor", "response_part", "completion_gate", "compaction_preserver", "frontend_egress":
			if !p.PreservesToolOutput {
				return fmt.Errorf("unproven %s:%s", p.Surface, p.ID)
			}
		}
	}
	return nil
}

func TestCompileGeneration_UsesBoundParticipantsAndSelectedEgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		features          []config.PluginConfig
		bus               *corehooks.Bus
		overlay           string
		report            int
		conflict          string
		disabledValidator bool
	}{
		{name: "real response noops", features: []config.PluginConfig{{ID: "parts-noop", Enabled: true}, {ID: "tool-reactor-noop", Enabled: true}}, report: 1},
		{name: "registered disabled mutator", features: []config.PluginConfig{{ID: "ref-tool-prefix", Enabled: false}}, report: 1},
		{name: "enabled prefix mutator", features: []config.PluginConfig{{ID: "ref-tool-prefix", Enabled: true}}, report: 1, conflict: "ref-tool-prefix"},
		{name: "enabled policy reactor", features: []config.PluginConfig{{ID: "ref-tool-policy", Enabled: true}}, report: 1, conflict: "ref-tool-policy-reactor"},
		{name: "effective bus replaces declared safe bus", features: []config.PluginConfig{{ID: "parts-noop", Enabled: true}}, bus: corehooks.New(corehooks.Config{ResponsePartHooks: []hooks.ResponsePartHook{unknownResponseHook{}}}), report: 1, conflict: "request-noop-only"},
		{name: "effective empty bus removes declared mutator", features: []config.PluginConfig{{ID: "ref-tool-prefix", Enabled: true}}, bus: corehooks.New(corehooks.Config{}), report: 1},
		{name: "candidate completion gate", overlay: "gate", report: 1, conflict: "replacement-gate"},
		{name: "candidate release preserver", overlay: "preserver", report: 1, conflict: "release-preserver"},
		{name: "unreported egress", report: 0, conflict: "selected-frontend"},
		{name: "negative selected egress", report: -1, conflict: "selected-frontend"},
		{name: "mixed egress reports cannot upgrade", report: 2, conflict: "selected-frontend"},
		{name: "disabled validator costs no collection", disabledValidator: true, report: 0, bus: corehooks.New(corehooks.Config{ResponsePartHooks: []hooks.ResponsePartHook{panicOutputDeclaration{}}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps := newProcessForGeneration(t)
			called, mounted := 0, false
			if err := ps.FactoryCatalog.RegisterFrontend("selected-egress", func(mux *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
				mounted = true
				if tc.disabledValidator {
					if opts.ReportEgress != nil {
						t.Error("collector installed without a validator")
					}
				} else {
					if opts.ReportEgress == nil {
						t.Error("mounted egress received no collector")
					} else {
						switch tc.report {
						case 1:
							opts.ReportEgress(egressDeclaration(true))
						case -1:
							opts.ReportEgress(egressDeclaration(false))
						case 2:
							opts.ReportEgress(egressDeclaration(false))
							opts.ReportEgress(egressDeclaration(true))
						}
					}
				}
				mux.HandleFunc("/bound-egress", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := ps.FactoryCatalog.RegisterFeature("proof-feature", func(yaml.Node) (feature.FeatureBundle, error) {
				b := feature.BundleFromPlanes(feature.FrozenPlaneSet{}, nil)
				b.ValidateGeneration = func(view feature.GenerationView) error {
					called++
					if !mounted {
						t.Error("callback ran before actual frontend mount")
					}
					// The immutable view protects subsequent validators and the retained proof.
					detached := view.Participants()
					if len(detached) > 0 {
						detached[0].PreservesToolOutput = true
						detached[0].ID = "forged"
					}
					return requireOutputPreservation(view)
				}
				return b, nil
			}); err != nil {
				t.Fatal(err)
			}
			cfg := stubCandidateConfig(t, "validation", "valid", "validation:stub-default", []config.PluginConfig{{ID: "selected-frontend", Kind: "selected-egress", Enabled: true}})
			cfg.Plugins.Features = append([]config.PluginConfig{{ID: "proof-instance", Kind: "proof-feature", Enabled: !tc.disabledValidator}}, tc.features...)
			set := feature.NewContributionSet()
			switch tc.overlay {
			case "gate":
				if err := feature.Contribute(set, feature.PlaneCompletionGates, "overlay", []completion.Gate{unknownGate{}}); err != nil {
					t.Fatal(err)
				}
			case "preserver":
				if err := feature.Contribute(set, feature.PlaneCompactionPreservers, "overlay", []compaction.Preserver{unknownPreserver{}}); err != nil {
					t.Fatal(err)
				}
			}
			life := &overlapLife{}
			gen, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{
				Process: ps, Candidate: cfg, Bus: tc.bus, Compose: stdhttp.ComposeStandardHTTP,
				CandidateOpts: &runtimebundle.BuildOptions{FeaturePlanes: set.Freeze(), FeatureLifecycles: []aipplugin.Lifecycle{life}},
			})
			if tc.conflict != "" {
				if gen != nil {
					_ = gen.Close()
					t.Fatal("incompatible generation escaped")
				}
				if err == nil || !strings.Contains(err.Error(), tc.conflict) || !strings.Contains(err.Error(), "proof-instance") {
					t.Fatalf("missing instance/conflicting participant: %v", err)
				}
				if life.starts.Load() != 1 || life.stops.Load() != 1 {
					t.Fatalf("unpublished resources leaked: starts=%d stops=%d", life.starts.Load(), life.stops.Load())
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				gen.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/bound-egress", nil))
				if rr.Code != http.StatusAccepted {
					t.Fatalf("selected egress not mounted: %d", rr.Code)
				}
				if err := gen.Close(); err != nil {
					t.Fatal(err)
				}
				if life.stops.Load() != 1 {
					t.Fatal("retirement did not close generation resources exactly once")
				}
			}
			want := 1
			if tc.disabledValidator {
				want = 0
			}
			if called != want {
				t.Fatalf("validation calls=%d want=%d", called, want)
			}
		})
	}
}

type validationLife struct {
	overlapLife
	stopped chan struct{}
}

func (l *validationLife) Stop(context.Context) error {
	if l.stops.Add(1) == 1 {
		close(l.stopped)
	}
	return nil
}

func TestGenerationValidation_StartupReloadRollbackAndPinnedRetirement(t *testing.T) {
	t.Parallel()
	const base = `server: {address: "127.0.0.1:0"}
continuity: {in_memory: true, store: memory}
routing: {default_route: "local-stub:stub-default"}
diagnostics: {enabled: true, health_path: "/healthz"}
logging: {level: error}
plugins:
  frontends: [{id: openai-responses, enabled: true}]
  backends:
    - {id: openai-responses, enabled: false}
    - {id: local-stub, enabled: true, config: {text: "%s"}}
  features:
    - {id: compile-proof, kind: host-validation, enabled: true}
    - {id: ref-tool-prefix, enabled: %t}
`
	var calls atomic.Int32
	var lives []*validationLife
	var proofs []feature.GenerationView
	setup := func(reg *pluginreg.Registry) error {
		if err := localstubreg.RegisterInProcess(reg); err != nil {
			return err
		}
		return reg.RegisterFeature("host-validation", func(yaml.Node) (feature.FeatureBundle, error) {
			life := &validationLife{stopped: make(chan struct{})}
			lives = append(lives, life)
			b := feature.BundleFromPlanes(feature.FrozenPlaneSet{}, []aipplugin.Lifecycle{life})
			b.ValidateGeneration = func(view feature.GenerationView) error {
				calls.Add(1)
				proofs = append(proofs, view)
				var unknownMountedEgress bool
				for _, p := range view.Participants() {
					if p.Surface == "frontend_egress" && p.ID == "openai-responses" && !p.PreservesToolOutput {
						unknownMountedEgress = true
					}
					if p.Surface == "tool_reactor" && !p.PreservesToolOutput {
						return fmt.Errorf("conflicting %s", p.ID)
					}
				}
				if !unknownMountedEgress {
					t.Error("unreported stock egress was not recorded as unknown")
				}
				return nil
			}
			return b, nil
		})
	}
	path := writeHostConfig(t, fmt.Sprintf(base, "startup-invalid", true))
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{ConfigPath: path, LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP, RegistrySetup: setup})
	if host != nil {
		hostServeCleanup(t, host)
		t.Fatal("invalid startup published")
	}
	if err == nil || !strings.Contains(err.Error(), "ref-tool-prefix") {
		t.Fatalf("startup bypassed validation: %v", err)
	}
	if len(lives) != 1 || lives[0].stops.Load() != 1 {
		t.Fatalf("startup rollback leaked: lives=%d", len(lives))
	}
	path = writeHostConfig(t, fmt.Sprintf(base, "old-generation", false))
	host, err = runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{ConfigPath: path, LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP, RegistrySetup: setup})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hostServeCleanup(t, host) })
	old, ok := runtimebundle.HostManager(host).Acquire()
	if !ok {
		t.Fatal("no published startup generation")
	}
	defer old.Release()
	before := proofs[1].Participants()
	result := publishHostReload(t, host, path, fmt.Sprintf(base, "bad-generation", true))
	if result.Category == sdkreload.ResultPublished {
		t.Fatalf("invalid reload published: %+v", result)
	}
	if !strings.Contains(postResponses(t, host.HTTPHandler(), "stub-default"), "old-generation") {
		t.Fatal("failed reload replaced serving generation")
	}
	if len(lives) != 3 || lives[2].stops.Load() != 1 || lives[1].stops.Load() != 0 {
		t.Fatal("failed candidate cleanup touched serving resources")
	}
	result = publishHostReload(t, host, path, fmt.Sprintf(base, "new-generation", false))
	if result.Category != sdkreload.ResultPublished {
		t.Fatalf("valid reload: %+v", result)
	}
	if !strings.Contains(postResponses(t, host.HTTPHandler(), "stub-default"), "new-generation") {
		t.Fatal("replacement not serving")
	}
	if !strings.Contains(postResponses(t, old.Handler(), "stub-default"), "old-generation") {
		t.Fatal("pinned old generation changed")
	}
	if !reflect.DeepEqual(before, proofs[1].Participants()) {
		t.Fatal("candidate changed the old proof")
	}
	old.Release()
	select {
	case <-lives[1].stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("released generation did not retire")
	}
	if lives[1].stops.Load() != 1 {
		t.Fatal("retired generation retained resources")
	}
	if calls.Load() != 4 {
		t.Fatalf("validation calls=%d", calls.Load())
	}
}

type orderedFinalizer struct {
	id    string
	order int
}

func (f orderedFinalizer) ID() string { return f.id }
func (f orderedFinalizer) Order() int { return f.order }
func (orderedFinalizer) Finalize(context.Context, toolcall.CompletedCall, aipapi.ToolDef, []aipapi.ToolDef, toolcall.Meta) (toolcall.Result, error) {
	return toolcall.Result{Action: toolcall.ActionPass}, nil
}

type boundValidator struct {
	orderedFinalizer
	key *policydecision.BindingKey
}

func (boundValidator) ToolCallValidation(context.Context) (bool, error) { return true, nil }
func (boundValidator) ToolCallBufferingRequirement() toolcall.BufferingSpec {
	return toolcall.BufferingSpec{MaxArgsBytes: toolcall.MinMandatoryMaxArgsBytes, Overflow: toolcall.OverflowReject}
}
func (v boundValidator) NativeBatchKey() *policydecision.BindingKey { return v.key }
func (boundValidator) BeginNativeBatch() func(policydecision.TurnFacts) (bool, func(context.Context)) {
	return nil
}

type boundRelease struct{ key *policydecision.BindingKey }

func (boundRelease) ID() string                     { return "bound-release" }
func (boundRelease) Order() int                     { return 0 }
func (boundRelease) FailureMode() hooks.FailureMode { return hooks.FailClosed }
func (boundRelease) Handle(context.Context, aipapi.ToolEvent, toolpolicy.Meta, toolpolicy.Services) (toolpolicy.Decision, error) {
	return toolpolicy.DecisionAllow, nil
}

func (boundRelease) ValidateRelease(context.Context, aipapi.Event, toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	return toolpolicy.ReleaseResult{}, nil
}

func (boundRelease) AcceptRelease(context.Context, aipapi.Event, toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	return toolpolicy.ReleaseResult{}, nil
}
func (p boundRelease) NativeBatchKey() *policydecision.BindingKey { return p.key }
func (boundRelease) BeginNativeBatch() func(policydecision.TurnFacts) (bool, func(context.Context)) {
	return nil
}

type boundObserver struct{ key *policydecision.BindingKey }

func (boundObserver) ID() string                     { return "bound-observer" }
func (boundObserver) Order() int                     { return 0 }
func (boundObserver) FailureMode() hooks.FailureMode { return hooks.FailOpen }
func (boundObserver) Open(context.Context, response.StreamMeta, response.Services) (response.StreamObserver, error) {
	return nil, nil
}
func (boundObserver) ObserveAtRelease()                            {}
func (p boundObserver) NativeBatchKey() *policydecision.BindingKey { return p.key }
func (boundObserver) BeginNativeBatch() func(policydecision.TurnFacts) (bool, func(context.Context)) {
	return nil
}

func TestCompileGeneration_ProofUsesExecutionOrderAndInstalledReleaseRoles(t *testing.T) {
	t.Parallel()
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprint("validator-last=", last), func(t *testing.T) {
			ps := newProcessForGeneration(t)
			key := new(policydecision.BindingKey)
			if err := ps.FactoryCatalog.RegisterFeature("ordered-validation", func(yaml.Node) (feature.FeatureBundle, error) {
				validatorOrder := 0
				if last {
					validatorOrder = 20
				}
				set := feature.NewContributionSet()
				// Register the validator first; the callback must see execution order.
				if err := feature.Contribute(set, feature.PlaneToolCallFinalizers, "generic", []toolcall.Finalizer{
					boundValidator{orderedFinalizer{"binding-validator", validatorOrder}, key},
					orderedFinalizer{"ordinary-finalizer", 10},
				}); err != nil {
					return feature.FeatureBundle{}, err
				}
				if err := feature.Contribute(set, feature.PlaneToolCallPolicies, "generic", []toolpolicy.Policy{boundRelease{key}}); err != nil {
					return feature.FeatureBundle{}, err
				}
				if err := feature.Contribute(set, feature.PlaneStreamObserverFactories, "generic", []response.StreamObserverFactory{boundObserver{key}}); err != nil {
					return feature.FeatureBundle{}, err
				}
				b := feature.BundleFromPlanes(set.Freeze(), nil)
				b.ValidateGeneration = func(view feature.GenerationView) error {
					var finals []feature.GenerationParticipant
					release, observer := false, false
					for _, p := range view.Participants() {
						switch p.Surface {
						case "finalizer":
							finals = append(finals, p)
						case "tool_policy":
							release = p.ID == "bound-release" && p.ReleasePolicy && p.Binding == key
						case "stream_observer":
							observer = p.ID == "bound-observer" && p.ReleaseObserver && p.Binding == key
						}
					}
					if !release || !observer {
						t.Error("installed release roles or same binding identity lost")
					}
					if len(finals) != 2 {
						t.Fatalf("finalizers=%+v", finals)
					}
					p := finals[1]
					if p.ID != "binding-validator" || !p.TurnValidator || !p.CompleteToolValidation || p.Binding != key {
						return errors.New("binding-validator is not last")
					}
					if p.Index != 1 || p.Order != 20 {
						t.Errorf("invalid execution position: %+v", p)
					}
					return nil
				}
				return b, nil
			}); err != nil {
				t.Fatal(err)
			}
			cfg := stubCandidateConfig(t, "ordered", "ordered", "ordered:stub-default", nil)
			cfg.Plugins.Features = []config.PluginConfig{{ID: "ordered-instance", Kind: "ordered-validation", Enabled: true}}
			gen, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: ps, Candidate: cfg, Compose: stdhttp.ComposeStandardHTTP})
			if gen != nil {
				t.Cleanup(func() { _ = gen.Close() })
			}
			if last && err != nil {
				t.Fatal(err)
			}
			if !last && (err == nil || !strings.Contains(err.Error(), "binding-validator")) {
				t.Fatalf("misordered validator escaped: %v", err)
			}
		})
	}
}

func writeHostConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func publishHostReload(t *testing.T, host *runtimebundle.Host, path, body string) sdkreload.Result {
	t.Helper()
	candidate := filepath.Join(t.TempDir(), "candidate.yaml")
	if err := os.WriteFile(candidate, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceTestFile(candidate, path); err != nil {
		t.Fatal(err)
	}
	return host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI, AcceptedAt: time.Now().UTC(), SafeActor: "generation-validation-test"})
}
