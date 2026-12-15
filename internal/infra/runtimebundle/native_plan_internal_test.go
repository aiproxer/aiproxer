package runtimebundle

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/plugins/features/reftoolpolicy"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
)

func TestPlanNativeCandidate_DirectPrimaryBindsGenerationModelWithoutUpstream(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)

	plan, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "friendly",
		Call:     aipapi.Call{ID: "native-plan-1"},
	})
	if err != nil {
		t.Fatalf("planNativeCandidate: %v", err)
	}
	if plan.BackendID != "be" || plan.Model != "openai/gpt-a" || plan.UpstreamModel != "gpt-a" {
		t.Fatalf("unexpected planned candidate: %+v", plan)
	}
	if plan.EconomicRoute.BackendInstanceID != "be" || plan.EconomicRoute.BackendKind != "openai-legacy" {
		t.Fatalf("economic route = %+v, want be/openai-legacy from the generation", plan.EconomicRoute)
	}
	if plan.Admission.Kind != aipapi.NegotiationLossless {
		t.Fatalf("admission kind = %s, error = %v", plan.Admission.Kind, plan.Admission.Err())
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

// TestPlanNativeCandidate_NamedModelSelectorIsNotReExpanded proves a selector
// the caller's route authority already produced from a bare client model is
// planned exactly once: the second alias rule that matches the expanded
// selector must not rewrite it to another backend.
func TestPlanNativeCandidate_NamedModelSelectorIsNotReExpanded(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	exec := bundle.execution.executor
	aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{
		{Pattern: "^friendly$", Replacement: "be:openai/gpt-a"},
		{Pattern: "^be:openai/gpt-a$", Replacement: "be2:openai/gpt-a"},
	})
	if err != nil {
		t.Fatalf("alias resolver: %v", err)
	}
	exec.SelectorAliases = aliases

	ctx := routing.WithNamedModelPolicy(t.Context(), routing.NamedModelPolicy{
		Lookup:  func(string) routing.NamedModelMatch { return routing.NamedModelMatch{} },
		Aliases: aliases,
	})
	route := routing.NewPrefixSet(nil).ResolveNamedModel(ctx, "friendly", "")
	if route.Origin != routing.RouteOriginNamedModel || route.Selector != "be:openai/gpt-a" {
		t.Fatalf("route = %+v, want the named-model route be:openai/gpt-a", route)
	}

	plan, err := bundle.planNativeCandidate(routing.WithRouteOrigin(ctx, route.Origin), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: route.Selector,
		Call:     aipapi.Call{ID: "native-plan-named"},
	})
	if err != nil {
		t.Fatalf("planNativeCandidate: %v", err)
	}
	if plan.BackendID != "be" || plan.Model != "openai/gpt-a" {
		t.Fatalf("plan = %+v, want be/openai/gpt-a: the expanded selector must not be re-expanded", plan)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

// TestPlanNativeCandidate_UnknownModelRejectRefusesTheDefaultRoute proves a
// native plan follows the same unknown-model policy as the executor: a bare
// model that matched neither registry nor alias under
// routing.unknown_model=reject resolves to the default route with a reject
// fallback, and planning it must refuse with ModelNotFoundError instead of
// planning the default backend. Serving the default route anyway would be a
// silent degradation the operator explicitly refused.
func TestPlanNativeCandidate_UnknownModelRejectRefusesTheDefaultRoute(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	exec := bundle.execution.executor

	ctx := routing.WithNamedModelPolicy(t.Context(), routing.NamedModelPolicy{
		Lookup:        func(string) routing.NamedModelMatch { return routing.NamedModelMatch{} },
		Aliases:       exec.SelectorAliases,
		RejectUnknown: true,
	})
	route := routing.NewPrefixSet(nil).ResolveNamedModel(ctx, "missing", "be:openai/gpt-a")
	if route.Origin != routing.RouteOriginDefault || !route.ModelFallback.Reject || route.ModelFallback.Requested != "missing" {
		t.Fatalf("route = %+v, want the default route with a reject fallback for missing", route)
	}
	// Bind the route authority into ctx exactly as the frontend pipeline does:
	// origin plus the model fallback for a default route.
	planCtx := route.BindRegistryModel(routing.WithModelFallback(
		routing.WithRouteOrigin(ctx, route.Origin), route.ModelFallback))

	plan, err := bundle.planNativeCandidate(planCtx, NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: route.Selector,
		Call:     aipapi.Call{ID: "native-plan-unknown-reject"},
	})
	var notFound *routing.ModelNotFoundError
	if !errors.As(err, &notFound) || notFound.Model != "missing" {
		t.Fatalf("plan = %+v, err = %v, want ModelNotFoundError for missing", plan, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_AppliesGenerationCatalogOverrides(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	exec := bundle.execution.executor
	be := exec.Backends["be"]
	be.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	exec.Backends["be"] = be
	call := aipapi.Call{Tools: []aipapi.ToolDef{{Name: "lookup"}}}
	input := NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "openai", Call: call}
	baseline, err := bundle.planNativeCandidate(t.Context(), input)
	if err != nil || baseline.Admission.Kind != aipapi.NegotiationLossless {
		t.Fatalf("baseline admission = %v, err = %v", baseline.Admission, err)
	}
	exec.CatalogResolver = modelcatalog.NewCatalogResolver(nil, modelcatalog.NewOverrideResolver(modelcatalog.OverrideSet{
		Pair: map[string]modelcatalog.ModelFacts{"be:openai/gpt-a": {Tools: modelcatalog.CapabilityUnsupported}},
	}), true, nil)
	got, err := bundle.planNativeCandidate(t.Context(), input)
	if err == nil && got.Admission.Kind == aipapi.NegotiationLossless {
		t.Fatal("planner ignored the generation's tools override")
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_MatchesInteractiveContextLimit(t *testing.T) {
	bundle, opens, requests := nativePlannerFixture(t)
	ex := bundle.execution.executor
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.TerminalUsageSink = runtime.TestExecutor().TerminalUsageSink
	testkit.WireConformanceExecutorSecureSession(t, ex)
	catalog := modelcatalog.NewCatalogRuntime(modelcatalog.RuntimeConfig{})
	catalog.PublishSnapshot(modelcatalog.Snapshot{Generation: "local", Index: modelcatalog.NewSnapshotIndex(map[string]modelcatalog.ModelFacts{
		"openai/gpt-a": {ContextLimit: modelcatalog.LimitFact{State: modelcatalog.LimitPresent, Tokens: 16}},
	})})
	bundle.models.catalog = catalog
	ex.CatalogResolver = modelcatalog.NewCatalogResolver(nil, nil, true, catalog)
	ex.EligibilityResolver = modelcatalog.NewEligibilityResolver(modelcatalog.DefaultSizeEstimator{})
	ctx := bundle.BindModelViews(t.Context())
	in := NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "be:openai/gpt-a", Protocol: "openai"}
	in.Call = aipapi.Call{
		Route: aipapi.RouteIntent{Selector: in.Selector},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("long prompt ", 100)}}}},
	}
	call := aipapi.CloneCall(in.Call)
	stream, err := ex.Execute(ctx, &call)
	if stream != nil {
		_ = stream.Close()
	}
	if !errors.Is(err, aipapi.ErrAllCandidatesContextLimitExceeded) {
		t.Fatalf("ordinary admission = %v, want context-limit exclusion", err)
	}
	if plan, err := bundle.planNativeCandidate(ctx, in); !errors.Is(err, aipapi.ErrAllCandidatesContextLimitExceeded) || plan.BackendID != "" {
		t.Errorf("native admission = (%q, %v), want context-limit exclusion without a plan", plan.BackendID, err)
	}
	assertNativePlannerNoUpstream(t, opens, requests)
}

type mustNotCheckNativeEligibility struct{ runtime.EligibilityResolver }

type mustNotEstimateNativeSize struct{}

func (mustNotEstimateNativeSize) Estimate(context.Context, aipapi.Call) modelcatalog.SizeEstimate {
	panic("native planner called an uncertified size estimator")
}

func TestPlanNativeCandidate_RefusesUncertifiedEligibility(t *testing.T) {
	bundle, opens, requests := nativePlannerFixture(t)
	for _, resolver := range []runtime.EligibilityResolver{
		mustNotCheckNativeEligibility{},
		modelcatalog.NewEligibilityResolver(mustNotEstimateNativeSize{}),
	} {
		bundle.execution.executor.EligibilityResolver = resolver
		in := NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "openai"}
		if plan, err := bundle.planNativeCandidate(t.Context(), in); !errors.Is(err, errNativeEligibilityResolverUnsupported) || plan.BackendID != "" {
			t.Errorf("uncertified %T produced a usable plan: %+v, %v", resolver, plan, err)
		}
	}
	assertNativePlannerNoUpstream(t, opens, requests)
}

func TestHostPlansNativeCandidateOnRequestGenerationAcrossPublish(t *testing.T) {
	t.Parallel()
	manager := runtimehost.NewManager(4, nil)
	host := &Host{manager: manager}
	old, oldOpens, oldRequests := nativePlannerFixture(t)
	next, nextOpens, nextRequests := nativePlannerFixture(t)
	next.execution.backendKinds["be"] = "next-kind"
	old.execution.nativeBindings = map[string]nativeBinding{
		"be": {ref: "old-binding", expires: time.Now().Add(time.Hour), requester: &httpclient.BoundRequester{}},
	}
	next.execution.nativeBindings = map[string]nativeBinding{
		"be": {ref: "new-binding", expires: time.Now().Add(time.Hour), requester: &httpclient.BoundRequester{}},
	}
	input := NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "openai"}
	var oldContext context.Context
	next.publication.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plan, err := host.PlanNative(r.Context(), input)
		if err != nil || plan.EconomicRoute.BackendKind != "next-kind" || plan.CredentialRef != "new-binding" {
			t.Errorf("new request: route=%+v, binding=%q, err=%v", plan.EconomicRoute, plan.CredentialRef, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	nextGen := manager.PrepareRequestPlane("next", next)
	old.publication.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldContext = r.Context()
		if err := manager.Publish(nextGen); err != nil {
			t.Fatalf("publish replacement: %v", err)
		}
		plan, err := host.PlanNative(r.Context(), input)
		if err != nil || plan.EconomicRoute.BackendKind != "openai-legacy" || plan.CredentialRef != "old-binding" {
			t.Errorf("in-flight request: route=%+v, binding=%q, err=%v", plan.EconomicRoute, plan.CredentialRef, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := manager.Publish(manager.PrepareRequestPlane("old", old)); err != nil {
		t.Fatal(err)
	}
	dispatcher := runtimehost.NewGenerationDispatcher(manager)
	for range 2 {
		rec := httptest.NewRecorder()
		dispatcher.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("dispatcher status = %d", rec.Code)
		}
	}
	if _, err := host.PlanNative(oldContext, input); !errors.Is(err, errNativeGenerationUnavailable) {
		t.Fatalf("released request binding: %v", err)
	}
	assertNativePlannerNoUpstream(t, oldOpens, oldRequests)
	assertNativePlannerNoUpstream(t, nextOpens, nextRequests)
}

func TestHostPlansNativeCandidate_RefusesUnverifiedBinding(t *testing.T) {
	t.Parallel()
	manager := runtimehost.NewManager(4, nil)
	host := &Host{manager: manager}
	bundle, opens, requests := nativePlannerFixture(t)
	bundle.publication.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plan, err := host.PlanNative(r.Context(), NativePlanRequest{
			Selector: "friendly", Protocol: "openai", Endpoint: "/v1/chat/completions",
		})
		if !errors.Is(err, ErrNativeBindingGone) || plan.BackendID != "" {
			t.Errorf("unverified binding: backend=%q, err=%v", plan.BackendID, err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := manager.Publish(manager.PrepareRequestPlane("test", bundle)); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	runtimehost.NewGenerationDispatcher(manager).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/batches", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("dispatcher status = %d", rec.Code)
	}
	assertNativePlannerNoUpstream(t, opens, requests)
}

func TestPlanNativeCandidate_UsesBoundRegistryInsteadOfExecutorFallback(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	view := bundle.execution.executor.BoundRegistry
	bundle.execution.executor.BoundRegistry = modelregistry.EmptyBoundView()
	ctx := modelregistry.WithBoundView(t.Context(), view)
	plan, err := bundle.planNativeCandidate(ctx, NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "openai"})
	if err != nil || plan.UpstreamModel != "gpt-a" {
		t.Fatalf("planning against request view: model=%q, err=%v", plan.UpstreamModel, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesMismatchedProtocolWithoutResolvingCaps(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	be := bundle.execution.executor.Backends["be"]
	be.NativePlanProtocol = "openai"
	var facts atomic.Int32
	be.ResolveCaps = func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.BackendCaps {
		facts.Add(1)
		return be.Caps
	}
	bundle.execution.executor.Backends["be"] = be
	if _, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "anthropic"}); !errors.Is(err, ErrNativeProtocolMismatch) {
		t.Fatalf("unexpected mismatched protocol decision: %v", err)
	}
	for _, endpoint := range []string{"", "/v1/responses"} {
		in := NativePlanRequest{Selector: "friendly", Protocol: "openai", Endpoint: endpoint}
		plan, err := bundle.planNativeCandidate(t.Context(), in)
		if !errors.Is(err, ErrNativeProtocolMismatch) || plan.BackendID != "" {
			t.Errorf("endpoint %q: plan backend=%q, err=%v", endpoint, plan.BackendID, err)
		}
	}
	if facts.Load() != 0 {
		t.Fatal("protocol or endpoint mismatch resolved capability facts")
	}
	if _, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Selector: "friendly", Protocol: "openai"}); err != nil {
		t.Fatalf("local certified capability resolution: %v", err)
	}
	if facts.Load() != 1 {
		t.Fatalf("local capability resolutions = %d, want 1", facts.Load())
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesUnknownBackendKindWithoutUpstream(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	delete(bundle.execution.backendKinds, "be")
	plan, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "friendly"})
	if err == nil || plan.BackendID != "" {
		t.Fatalf("missing backend kind produced a usable plan: %+v, %v", plan, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RejectsNonDirectCompositionsWithoutUpstream(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	for _, selector := range []string{
		"be:m|be2:m",
		"be:m^be2:m",
		"parallel:be:m!be2:m",
	} {
		t.Run(selector, func(t *testing.T) {
			_, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
				Protocol: "openai",
				Endpoint: "/v1/chat/completions",
				Selector: selector,
				Call:     aipapi.Call{ID: "native-plan-reject"},
			})
			if !errors.Is(err, errNativeRouteNotDirect) {
				t.Fatalf("error = %v, want errNativeRouteNotDirect", err)
			}
		})
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_UsesCurrentAdmissionAuthorityForMandatoryPolicy(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	cacheDirective, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{
		ID:                 "native-plan-policy",
		SemanticExtensions: []aipapi.SemanticExtension{cacheDirective},
	}

	relaxed, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "be:openai/gpt-a", Call: call})
	if err != nil {
		t.Fatalf("interoperable admission: %v", err)
	}
	if relaxed.Admission.Kind != aipapi.NegotiationDowngrade {
		t.Fatalf("interoperable admission kind = %s, want downgrade", relaxed.Admission.Kind)
	}

	_, err = bundle.planNativeCandidate(capabilities.WithStrictCacheControl(context.Background()), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "be:openai/gpt-a",
		Call:     call,
	})
	if !errors.Is(err, errNativeCandidateAdmission) {
		t.Fatalf("strict admission error = %v, want errNativeCandidateAdmission", err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_OrderedCallerUnmutated(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	be := bundle.execution.executor.Backends["be"]
	be.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems, aipapi.CapabilityTools)
	bundle.execution.executor.Backends["be"] = be

	orderedIn := NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "friendly",
		Call: aipapi.Call{
			ID:           "native-plan-ordered",
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be terse")}}},
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
				{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "weather", Arguments: `{"city":"SF"}`}},
				{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "weather", Output: "72F"}},
			},
		},
	}
	orderedBefore := aipapi.CloneCall(orderedIn.Call)
	orderedPlan, err := bundle.planNativeCandidate(context.Background(), orderedIn)
	if err != nil {
		t.Fatalf("ordered plan: %v", err)
	}
	if orderedPlan.BackendID == "" || orderedPlan.Model == "" {
		t.Fatalf("ordered plan must bind a candidate: %+v", orderedPlan)
	}
	if !reflect.DeepEqual(orderedIn.Call, orderedBefore) {
		t.Fatalf("caller Call must stay unmutated: got %+v want %+v", orderedIn.Call, orderedBefore)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

type nativeBatchProbe struct {
	request.AttemptTransform
	key                          policydecision.BindingKey
	begins, checks, observations int
	records                      []policydecision.Record
}

func (p *nativeBatchProbe) OnPolicyDecision(_ context.Context, record policydecision.Record) error {
	p.records = append(p.records, record)
	return nil
}

func (*nativeBatchProbe) ID() string                                   { return "native-proof-fixture" }
func (*nativeBatchProbe) Order() int                                   { return 0 }
func (*nativeBatchProbe) FailureMode() sdkhooks.FailureMode            { return sdkhooks.FailClosed }
func (p *nativeBatchProbe) NativeBatchKey() *policydecision.BindingKey { return &p.key }
func (p *nativeBatchProbe) BeginNativeBatch() func(policydecision.TurnFacts) (bool, func(context.Context)) {
	p.begins++
	return func(f policydecision.TurnFacts) (bool, func(context.Context)) {
		p.checks++
		return f.Scope.TenantID.String() == "fixture" && f.SessionKnown && f.LogicalRoute == "friendly", func(ctx context.Context) {
			p.observations++
			const stage = aipfeature.StageIDPreRequest
			extensions.PublishPolicyDecision(ctx, policydecision.Record{Stage: stage, Provider: policydecision.ProviderRef{ID: p.ID(), Stage: stage}, Outcome: policydecision.OutcomeSkip, Effect: policydecision.EffectNone, ReasonCode: "fixture"})
		}
	}
}

func TestPlanNativeCandidate_AdmitsBatchWithNeutralCatalog(t *testing.T) {
	t.Parallel()
	bundle, opens, requests := nativePlannerFixture(t)
	cs := aipfeature.NewContributionSet()
	filter := reftoolpolicy.NewToolCatalogFilter(reftoolpolicy.Config{})
	if err := aipfeature.Contribute(cs, aipfeature.PlaneToolCatalogFilters, filter.ID(), []toolcatalog.Filter{filter}); err != nil {
		t.Fatal(err)
	}
	bundle.execution.executor.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: cs.Freeze()})
	ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{TenantID: scope.Known("fixture")})
	input := NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "friendly"}
	_, nonBatch := bundle.planNativeCandidate(ctx, input)
	_, batch := bundle.planNativeCandidate(extensions.WithNativeBatchPlanning(ctx), input)
	assertNativePlannerNoUpstream(t, opens, requests)
	if nonBatch != nil || batch != nil {
		t.Fatalf("previously eligible text-only item, Shield absent, standard neutral catalog: non-Batch error=%v, Batch error=%v", nonBatch, batch)
	}
}

type nativeUnprovenPreRequest struct{ prerequest.Handler }

func (nativeUnprovenPreRequest) ID() string                        { return "unproven-pre-request" }
func (nativeUnprovenPreRequest) Order() int                        { return 0 }
func (nativeUnprovenPreRequest) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func TestPlanNativeCandidate_RefusesUnprovenRequestPlanesInBatch(t *testing.T) {
	t.Parallel()
	for _, plane := range []string{"pre-request", "attempt"} {
		t.Run(plane, func(t *testing.T) {
			bundle, opens, requests := nativePlannerFixture(t)
			cs := aipfeature.NewContributionSet()
			var err error
			if plane == "pre-request" {
				err = aipfeature.Contribute(cs, aipfeature.PlanePreRequestHandlers, plane, []prerequest.Handler{nativeUnprovenPreRequest{}})
			} else {
				transform := struct{ request.AttemptTransform }{&nativeBatchProbe{}}
				err = aipfeature.Contribute(cs, aipfeature.PlaneAttemptTransforms, plane, []request.AttemptTransform{transform})
			}
			if err != nil {
				t.Fatal(err)
			}
			bundle.execution.executor.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: cs.Freeze()})
			ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{TenantID: scope.Known("fixture")})
			input := NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "friendly"}
			plan, err := bundle.planNativeCandidate(extensions.WithNativeBatchPlanning(ctx), input)
			if !errors.Is(err, errNativeMandatoryPolicyUnavailable) || plan.BackendID != "" {
				t.Errorf("unproven %s returned route %q err=%v", plane, plan.BackendID, err)
			}
			assertNativePlannerNoUpstream(t, opens, requests)
		})
	}
}

func TestNativeBatchProofIsPerItemAndBindsDurableAdmission(t *testing.T) {
	t.Parallel()
	bundle, opens, requests := nativePlannerFixture(t)
	next, _, _ := nativePlannerFixture(t)
	for _, b := range []*GenerationBundle{bundle, next} {
		b.execution.nativeBindings = map[string]nativeBinding{"be": {ref: "binding", expires: time.Now().Add(time.Hour), requester: &httpclient.BoundRequester{}}}
	}
	p := &nativeBatchProbe{}
	cs := aipfeature.NewContributionSet()
	if err := aipfeature.Contribute(cs, aipfeature.PlaneAttemptTransforms, "probe", []request.AttemptTransform{p}); err != nil {
		t.Fatal(err)
	}
	bundle.execution.executor.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: cs.Freeze(), PolicyObserver: p})
	mgr := runtimehost.NewGuardedManager(4, nil, nil)
	host := &Host{manager: mgr}
	input := NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "friendly"}
	bundle.publication.handler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		base := scope.WithScope(r.Context(), scope.PrincipalScopeView{TenantID: scope.Known("fixture")})
		base = routing.WithRouteOrigin(base, routing.RouteOriginOverride)
		if _, err := host.PlanNative(base, input); !errors.Is(err, errNativeMandatoryPolicyUnavailable) {
			t.Fatalf("interactive bypass: %v", err)
		}
		if _, err := host.PlanNative(extensions.WithNativeBatchPlanning(r.Context()), input); !errors.Is(err, errNativeMandatoryPolicyUnavailable) {
			t.Fatalf("unverified scope: %v", err)
		}
		batch := extensions.WithNativeBatchPlanning(base)
		if _, err := host.PlanNative(batch, input); err != nil {
			t.Fatal(err)
		}
		second := input
		second.Selector = "be:openai/gpt-a"
		if _, err := host.PlanNative(batch, second); !errors.Is(err, errNativeMandatoryPolicyUnavailable) {
			t.Fatalf("second item did not veto: %v", err)
		}
		noWrite := func() error { t.Error("durable intent written for an unproven submission"); return nil }
		if err := host.WithNativeAdmission(batch, "be", "binding", noWrite); !errors.Is(err, ErrNativeBindingGone) {
			t.Fatalf("denied submission eligible for intent: %v", err)
		}
		batch = extensions.WithNativeBatchPlanning(base)
		for range 2 {
			if _, err := host.PlanNative(batch, input); err != nil {
				t.Fatal(err)
			}
		}
		if p.observations != 0 || len(p.records) != 0 {
			t.Fatal("observation published before intent")
		}
		if err := host.WithNativeAdmission(batch, "be", "binding", func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if p.begins != 3 || p.checks != 4 || p.observations != 1 {
			t.Fatalf("snapshots=%d proofs=%d observations=%d", p.begins, p.checks, p.observations)
		}
		if len(p.records) != 1 || p.records[0].Provider.ID != p.ID() || p.records[0].ReasonCode != "fixture" {
			t.Fatalf("native decision not published through admitted observer: %+v", p.records)
		}
		batch = extensions.WithNativeBatchPlanning(base)
		if _, err := host.PlanNative(batch, input); err != nil {
			t.Fatal(err)
		}
		if err := mgr.Publish(mgr.PrepareRequestPlane("next", next)); err != nil {
			t.Fatal(err)
		}
		if err := host.WithNativeAdmission(batch, "be", "binding", noWrite); !errors.Is(err, ErrNativeBindingGone) {
			t.Fatalf("generation change accepted without compatibility proof: %v", err)
		}
	})
	if err := mgr.Publish(mgr.PrepareRequestPlane("initial", bundle)); err != nil {
		t.Fatal(err)
	}
	runtimehost.NewGenerationDispatcher(mgr).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/batches", nil))
	assertNativePlannerNoUpstream(t, opens, requests)
}

type nativeMustNotEvaluateGuard struct{ secretguard.Guard }

func (nativeMustNotEvaluateGuard) ID() string { return "native-mandatory-guard" }
func (nativeMustNotEvaluateGuard) Order() int { return 0 }
func (nativeMustNotEvaluateGuard) FailureMode() secretguard.FailureMode {
	return secretguard.FailClosed
}

func TestPlanNativeCandidate_RefusesUnappliedSecretGuard(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	cs := aipfeature.NewContributionSet()
	if err := aipfeature.Contribute(cs, aipfeature.PlaneSecretGuards, "native-test", []secretguard.Guard{nativeMustNotEvaluateGuard{}}); err != nil {
		t.Fatal(err)
	}
	bundle.execution.executor.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: cs.Freeze()})
	plan, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "be:openai/gpt-a"})
	if !errors.Is(err, errNativeMandatoryPolicyUnavailable) || plan.BackendID != "" {
		t.Fatalf("active guard produced route %q, error %v", plan.BackendID, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesUncertifiedSubmitHook(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	bus := hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{struct{ sdkhooks.SubmitHook }{}}})
	bundle.execution.executor.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{})
	plan, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "be:openai/gpt-a"})
	if !errors.Is(err, errNativeMandatoryPolicyUnavailable) || plan.BackendID != "" {
		t.Fatalf("uncertified submit hook produced route %q, error %v", plan.BackendID, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesUnappliedRequestAuthority(t *testing.T) {
	t.Parallel()
	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	bundle.execution.executor.RequestCoordinator = &authoritycoord.RequestCoordinator{Slots: []authoritycoord.RequestSlot{{ID: "native-request-policy"}}}
	plan, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{Endpoint: "/v1/chat/completions", Protocol: "openai", Selector: "be:openai/gpt-a"})
	if !errors.Is(err, errNativeMandatoryPolicyUnavailable) || plan.BackendID != "" {
		t.Fatalf("unapplied request authority produced route %q, error %v", plan.BackendID, err)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RejectsUnsupportedMandatoryCapability(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	plan, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "be:openai/gpt-a",
		Call: aipapi.Call{
			ID: "native-plan-mandatory",
			Items: []aipapi.Item{{
				Kind:   aipapi.ItemKindMessage,
				ID:     "assistant-1",
				Status: aipapi.ItemStatusCompleted,
				Role:   aipapi.RoleAssistant,
				Phase:  aipapi.AssistantPhaseFinalAnswer,
				Content: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartText,
					Text: "answer",
				}},
			}},
		},
	})
	if !errors.Is(err, errNativeCandidateAdmission) {
		t.Fatalf("error = %v, want errNativeCandidateAdmission", err)
	}
	if plan.BackendID != "" || plan.UpstreamModel != "" || plan.EconomicRoute.BackendInstanceID != "" {
		t.Fatalf("denied admission exposed route facts: %+v", plan)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesConnectorProfileResolutionWithoutRPC(t *testing.T) {
	bundle, fixture := nativePlannerConnectorFixture(t)
	ctx := context.Background()
	call := aipapi.Call{ID: "native-plan-no-connector-io"}

	// Positive control at the same process boundary the guard counts: the
	// adapter's ResolveCaps reaches this connector's ResolveProfile endpoint.
	controlCandidate := routing.AttemptCandidate{Primary: routing.Primary{
		Backend: fixture.instance,
		Model:   "openai/test-model",
	}}
	controlBefore := fixture.server.count()
	_ = execbackend.EffectiveCaps(ctx, fixture.backend, call, controlCandidate)
	if got := fixture.server.count(); got <= controlBefore {
		t.Fatalf("connector profile RPCs = %d, want more than %d: the tripwire is not live", got, controlBefore)
	}

	before := fixture.server.count()
	_, err := bundle.planNativeCandidate(ctx, NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "openai:openai/test-model",
		Call:     call,
	})
	after := fixture.server.count()
	t.Logf("connector profile RPCs before planner=%d after planner=%d; planner error=%v", before, after, err)
	if after != before {
		t.Fatalf("connector profile RPCs = %d, want unchanged %d: the planner resolved dynamic connector facts", after, before)
	}
	if !errors.Is(err, ErrNativeProtocolMismatch) {
		t.Fatalf("error = %v, want ErrNativeProtocolMismatch", err)
	}
}

func TestPlanNativeCandidate_ObservesCertifiedSupportOnce(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	var calls atomic.Int64
	exec := bundle.execution.executor
	backend := exec.Backends["be"]
	backend.ResolveSupport = func(context.Context, aipapi.Call, routing.AttemptCandidate) execbackend.SupportObservation {
		calls.Add(1)
		return execbackend.SupportObservation{Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming)}
	}
	exec.Backends["be"] = backend
	exec.CapsResolver = backendSupportResolver(exec.Backends)

	plan, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "be:openai/gpt-a",
		Call:     aipapi.Call{ID: "native-plan-stock-map"},
	})
	if err != nil {
		t.Fatalf("planNativeCandidate: %v", err)
	}
	if plan.Admission.Kind != aipapi.NegotiationLossless {
		t.Fatalf("admission kind = %s, want lossless", plan.Admission.Kind)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("support observations = %d, want one", got)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

func TestPlanNativeCandidate_RefusesUnknownCapabilityResolverWithoutCallingIt(t *testing.T) {
	t.Parallel()

	bundle, opens, upstreamRequests := nativePlannerFixture(t)
	resolver := &nativeCountingResolver{}
	bundle.execution.executor.CapsResolver = resolver

	_, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
		Protocol: "openai",
		Endpoint: "/v1/chat/completions",
		Selector: "be:openai/gpt-a",
		Call:     aipapi.Call{ID: "native-plan-unknown-resolver"},
	})
	if !errors.Is(err, errNativeCapabilityResolverUnsupported) {
		t.Fatalf("error = %v, want errNativeCapabilityResolverUnsupported", err)
	}
	if got := resolver.calls.Load(); got != 0 {
		t.Fatalf("unknown resolver calls = %d, want zero", got)
	}
	assertNativePlannerNoUpstream(t, opens, upstreamRequests)
}

type nativeCountingResolver struct{ calls atomic.Int64 }

func (r *nativeCountingResolver) DescribeCandidate(context.Context, routing.AttemptCandidate, aipapi.Call) aipapi.BackendCaps {
	r.calls.Add(1)
	return aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
}

func TestPlanNativeCandidate_RefusesUnknownExecutionClassWithoutFactResolution(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		class aipsdk.BackendExecutionClass
		known bool
	}{
		{name: "unknown", class: aipsdk.BackendExecutionUnknown, known: false},
		{name: "agent_runtime", class: aipsdk.BackendExecutionAgentRuntime, known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, opens, upstreamRequests := nativePlannerFixtureWithClass(t, tc.class, tc.known)
			_, err := bundle.planNativeCandidate(context.Background(), NativePlanRequest{
				Protocol: "openai",
				Endpoint: "/v1/chat/completions",
				Selector: "be:openai/gpt-a",
				Call:     aipapi.Call{ID: "native-plan-class"},
			})
			if !errors.Is(err, errNativeBackendExecutionUnsupported) {
				t.Fatalf("error = %v, want errNativeBackendExecutionUnsupported", err)
			}
			assertNativePlannerNoUpstream(t, opens, upstreamRequests)
		})
	}
}

func nativePlannerConnectorFixture(t *testing.T) (*GenerationBundle, *connectorSessionFixture) {
	t.Helper()

	fixture := newConnectorSessionFixture(t, "openai")
	registry := modelregistry.NewRuntime(modelregistry.RuntimeConfig{
		Inventories: []modelregistry.BackendInventory{{
			BackendID:       fixture.instance,
			Kind:            "openai-responses",
			BackendPrefixes: []string{"openai-responses"},
			Provider: &nativePlannerInventory{models: []modelinventory.Model{{
				CanonicalID: "openai/test-model",
				NativeID:    "test-model",
			}}},
		}},
		Cache: nativePlannerUnavailableCache{},
	})
	if err := registry.Start(context.Background()); err != nil {
		t.Fatalf("start model registry: %v", err)
	}
	exec := runtime.NewExecutor(runtime.ExecutorConfig{
		Core: runtime.CoreRuntime{
			Backends:      map[string]execbackend.Backend{fixture.instance: fixture.backend},
			BoundRegistry: registry.BoundView(),
		},
		Routing: runtime.RoutingRuntime{
			DefaultBackend:             fixture.instance,
			ExecutionCompositionPolicy: config.ExecutionCompositionSafe,
			BackendExecutionResolver: routing.BackendExecutionResolverFunc(func(id string) (aipsdk.BackendExecutionClass, bool) {
				if id == fixture.instance {
					return aipsdk.BackendExecutionInference, true
				}
				return aipsdk.BackendExecutionUnknown, false
			}),
		},
	})
	exec.CapsResolver = capabilities.MapResolver{fixture.instance: func(ctx context.Context, cand routing.AttemptCandidate, call aipapi.Call) aipapi.BackendCaps {
		return execbackend.EffectiveCaps(ctx, fixture.backend, call, cand)
	}}
	return newGenerationBundle(generationBundleInput{executor: exec}), fixture
}

func nativePlannerFixture(t *testing.T) (*GenerationBundle, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	return nativePlannerFixtureWithClass(t, aipsdk.BackendExecutionInference, true)
}

func nativePlannerFixtureWithClass(t *testing.T, class aipsdk.BackendExecutionClass, known bool) (*GenerationBundle, *atomic.Int64, *atomic.Int64) {
	t.Helper()

	registry := modelregistry.NewRuntime(modelregistry.RuntimeConfig{
		Inventories: []modelregistry.BackendInventory{{
			BackendID:       "be",
			Kind:            "openai-responses",
			BackendPrefixes: []string{"openai-responses"},
			Provider: &nativePlannerInventory{models: []modelinventory.Model{{
				CanonicalID: "openai/gpt-a",
				NativeID:    "gpt-a",
			}}},
		}},
		Cache: nativePlannerUnavailableCache{},
	})
	if err := registry.Start(context.Background()); err != nil {
		t.Fatalf("start model registry: %v", err)
	}

	aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{{
		Pattern:     "^friendly$",
		Replacement: "be:openai/gpt-a",
	}})
	if err != nil {
		t.Fatalf("alias resolver: %v", err)
	}

	var opens, upstreamRequests atomic.Int64
	recordingUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamRequests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(recordingUpstream.Close)
	tripwireOpen := func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		opens.Add(1)
		resp, err := recordingUpstream.Client().Get(recordingUpstream.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return nil, errors.New("native planner opened an upstream attempt")
	}
	backend := execbackend.Backend{
		NativePlanProtocol: "openai",
		NativePlanEndpoint: "/v1/chat/completions",
		Caps:               aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		Open:               tripwireOpen,
	}
	exec := runtime.NewExecutor(runtime.ExecutorConfig{
		Core: runtime.CoreRuntime{
			Backends: map[string]execbackend.Backend{
				"be":  backend,
				"be2": backend,
			},
			BoundRegistry: registry.BoundView(),
		},
		Routing: runtime.RoutingRuntime{
			DefaultBackend:             "be",
			SelectorAliases:            aliases,
			ExecutionCompositionPolicy: config.ExecutionCompositionSafe,
			BackendExecutionResolver: routing.BackendExecutionResolverFunc(func(string) (aipsdk.BackendExecutionClass, bool) {
				return class, known
			}),
		},
	})
	return newGenerationBundle(generationBundleInput{
		executor: exec, models: registry, backendKinds: map[string]string{"be": "openai-legacy", "be2": "other"},
	}), &opens, &upstreamRequests
}

func assertNativePlannerNoUpstream(t *testing.T, opens, upstreamRequests *atomic.Int64) {
	t.Helper()
	if got := opens.Load(); got != 0 {
		t.Fatalf("backend Open calls = %d, want zero", got)
	}
	if got := upstreamRequests.Load(); got != 0 {
		t.Fatalf("recorded upstream requests = %d, want zero", got)
	}
}

type nativePlannerInventory struct {
	models []modelinventory.Model
}

func (p *nativePlannerInventory) LoadModels(context.Context) (modelinventory.Snapshot, error) {
	return modelinventory.Snapshot{
		Source: modelinventory.SourceRemote,
		Models: append([]modelinventory.Model(nil), p.models...),
	}, nil
}

type nativePlannerUnavailableCache struct{}

func (nativePlannerUnavailableCache) Load(context.Context) (modelregistry.Snapshot, error) {
	return modelregistry.Snapshot{}, modelregistry.ErrSnapshotUnavailable
}

func (nativePlannerUnavailableCache) Save(context.Context, modelregistry.Snapshot) error { return nil }
