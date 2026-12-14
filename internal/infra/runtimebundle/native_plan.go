package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

var (
	errNativeGenerationUnavailable          = errors.New("runtimebundle: native generation executor unavailable")
	errNativeModelViewUnavailable           = errors.New("runtimebundle: native generation model view unavailable")
	errNativeRouteNotDirect                 = errors.New("runtimebundle: native route must be one direct primary")
	errNativeBackendUnavailable             = errors.New("runtimebundle: native route backend unavailable")
	errNativeBackendKindUnavailable         = errors.New("runtimebundle: native route backend kind unavailable")
	errNativeCandidateAdmission             = errors.New("runtimebundle: native candidate admission rejected")
	errNativeBackendExecutionUnsupported    = errors.New("runtimebundle: native backend execution class unsupported")
	errNativeCapabilityResolverUnsupported  = errors.New("runtimebundle: native capability resolver is not a local fact authority")
	errNativeCatalogResolverUnsupported     = errors.New("runtimebundle: native catalog resolver is not a local fact authority")
	errNativeEligibilityResolverUnsupported = errors.New("runtimebundle: native eligibility resolver is not a local fact authority")
	errNativeMandatoryPolicyUnavailable     = errors.New("runtimebundle: native planning cannot enforce active request safety policy")
)

// ErrNativeProtocolMismatch means the selected backend is not certified for the requested native protocol and endpoint.
var ErrNativeProtocolMismatch = errors.New("runtimebundle: native backend protocol mismatch or uncertified")

// NativePlanRequest carries the authoritative pre-I/O facts of one native
// batch line. Selector is the effective selector after the caller's route
// authority has run; it is never synthesized from a model-only request here.
type NativePlanRequest struct {
	Selector string
	Protocol string
	Endpoint string
	Call     aipapi.Call
}

// NativePlan is the immutable route/admission result the public
// native plan will embed. It carries no credential, client, or provider type.
type NativePlan struct {
	BackendID     string
	CredentialRef string
	Model         string
	UpstreamModel string
	// CloudRegion and ControlPlaneOrigin are the backend's own cloud facts,
	// copied verbatim. A non-cloud backend leaves both empty, so no caller has
	// to know which backends publish a control plane.
	CloudRegion        string
	ControlPlaneOrigin string
	Admission          aipapi.CandidateAdmissionResult
	EconomicRoute      sdkbilling.AdmissionRouteFact
}

// PlanNative uses the generation already selected by HTTP
// dispatch. The child pin prevents retirement during planning without ever
// acquiring the current generation or extending ownership beyond this call.
func (h *Host) PlanNative(ctx context.Context, in NativePlanRequest) (NativePlan, error) {
	if h == nil || h.manager == nil {
		return NativePlan{}, errNativeGenerationUnavailable
	}
	binding, ok := runtimehost.BindingFromContext(ctx)
	if !ok || binding.RuntimeInstanceID() != h.manager.InstanceID() {
		return NativePlan{}, errNativeGenerationUnavailable
	}
	pin, ok := binding.RetainPin(runtimehost.PinProvider)
	if !ok {
		return NativePlan{}, errNativeGenerationUnavailable
	}
	defer pin.Release()
	bundle, ok := pin.Generation().RequestPlane().(*GenerationBundle)
	if !ok {
		return NativePlan{}, errNativeGenerationUnavailable
	}
	plan, err := bundle.planNativeCandidate(ctx, in)
	if err != nil {
		return NativePlan{}, err
	}
	native := bundle.execution.nativeBindings[plan.BackendID]
	if !native.valid(native.ref, time.Now()) {
		return NativePlan{}, ErrNativeBindingGone
	}
	plan.CredentialRef = native.ref
	return plan, nil
}

// planNativeCandidate uses the executor's routing and admission policies with
// generation-bound views. It accepts only certified local inference facts and
// performs no backend I/O or prepared-send attestation.
func (b *GenerationBundle) planNativeCandidate(ctx context.Context, in NativePlanRequest) (NativePlan, error) {
	if b == nil || b.execution.executor == nil {
		return NativePlan{}, errNativeGenerationUnavailable
	}
	exec := b.execution.executor
	call := aipapi.CloneCall(in.Call)
	in.Call = call
	if exec.RequestCoordinator != nil && (exec.RequestCoordinator.Concurrency != nil || len(exec.RequestCoordinator.Slots) != 0) ||
		exec.AttemptCoordinator != nil && len(exec.AttemptCoordinator.Slots) != 0 {
		return NativePlan{}, errNativeMandatoryPolicyUnavailable
	}
	if snap := exec.RuntimeSnapshot; exec.AttemptGuard != nil || !snap.HookBus().NativeRequestSafe() || len(snap.SecretGuardsExecution()) != 0 ||
		len(snap.RequestTransforms()) != 0 || len(snap.RouteHintProviders()) != 0 || !snap.PermitsNativeRequest(ctx, b, in.Selector, routing.RouteOriginFromContext(ctx) == routing.RouteOriginOverride) {
		return NativePlan{}, errNativeMandatoryPolicyUnavailable
	}
	registry, bound := modelregistry.BoundViewFromContext(ctx)
	if !bound {
		registry = exec.BoundRegistry
	}
	if !registry.Active() {
		return NativePlan{}, errNativeModelViewUnavailable
	}

	candidates, selector, err := routing.ComposeInitialCandidates(
		in.Selector,
		exec.SelectorAliases,
		exec.DefaultBackend,
		exec.BackendExecutionResolver,
		exec.ExecutionCompositionPolicy,
		routing.DefaultRouteModelResolver(ctx, registry),
	)
	if err != nil {
		return NativePlan{}, fmt.Errorf("runtimebundle: native selector: %w", err)
	}
	if !routing.IsDirectPrimary(selector) || len(candidates) != 1 {
		return NativePlan{}, errNativeRouteNotDirect
	}
	candidate := candidates[0]
	backend, ok := exec.Backends[candidate.Primary.Backend]
	if !ok {
		return NativePlan{}, fmt.Errorf("%w: %q", errNativeBackendUnavailable, candidate.Primary.Backend)
	}
	release, err := b.models.models.AcquireBackendAdmission(ctx, candidate.Primary.Backend, candidate.Primary.WireModel())
	if err != nil {
		return NativePlan{}, fmt.Errorf("%w: %q", errNativeBackendUnavailable, candidate.Primary.Backend)
	}
	defer release()
	if exec.BackendExecutionResolver == nil {
		return NativePlan{}, fmt.Errorf("%w: %q: execution resolver unavailable", errNativeBackendExecutionUnsupported, candidate.Primary.Backend)
	}
	class, known := exec.BackendExecutionResolver.ResolveBackendExecution(candidate.Primary.Backend)
	if !known || class != aipsdk.BackendExecutionInference {
		return NativePlan{}, fmt.Errorf("%w: %q (class=%q, known=%t)", errNativeBackendExecutionUnsupported, candidate.Primary.Backend, class, known)
	}
	if in.Protocol == "" || backend.NativePlanProtocol != in.Protocol ||
		in.Endpoint == "" || backend.NativePlanEndpoint != in.Endpoint {
		return NativePlan{}, ErrNativeProtocolMismatch
	}
	switch exec.CapsResolver.(type) {
	case nil, backendSupportResolver:
	default:
		return NativePlan{}, fmt.Errorf("%w: %T", errNativeCapabilityResolverUnsupported, exec.CapsResolver)
	}

	backendKind := b.execution.backendKinds[candidate.Primary.Backend]
	if backendKind == "" {
		return NativePlan{}, errNativeBackendKindUnavailable
	}

	catalog, ok := exec.CatalogResolver.(*modelcatalog.CatalogResolverImpl)
	if exec.CatalogResolver != nil && (!ok || catalog == nil) {
		return NativePlan{}, errNativeCatalogResolverUnsupported
	}
	eligibility, ok := exec.EligibilityResolver.(*modelcatalog.EligibilityResolverImpl)
	if exec.EligibilityResolver != nil && (!ok || !eligibility.UsesLocalEstimator()) {
		return NativePlan{}, fmt.Errorf("%w: %T", errNativeEligibilityResolverUnsupported, exec.EligibilityResolver)
	}

	wire := routing.BackendFacingCandidate(candidate)
	facts := execbackend.EffectiveSupport(ctx, backend, in.Call, wire)
	catalogFacts := modelcatalog.EffectiveFacts{BackendCaps: facts.Caps, EffectiveCaps: facts.Caps}
	if catalog != nil {
		if _, bound := modelcatalog.BoundViewFromContext(ctx); !bound {
			ctx = modelcatalog.WithBoundView(ctx, b.models.catalog.BoundView())
		}
		catalogFacts = catalog.Resolve(ctx, candidate, in.Call, facts.Caps)
	}
	target := aipapi.LegacyProjectionTargetFromCaps(catalogFacts.EffectiveCaps, facts.Replay)
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), facts.Dialect.ExtensionTypes...)
	frozen := capabilities.NewFailoverRequirementSet(in.Call).Required

	admission := capabilities.AdmitCandidate(ctx, in.Call, in.Call.Invocation, candidate, capabilities.CandidateFacts{
		Caps:               catalogFacts.EffectiveCaps,
		TransportCaps:      execbackend.EffectiveTransportCaps(ctx, backend, in.Call, wire),
		ReplaySupport:      facts.Replay,
		DialectSupport:     facts.Dialect,
		ProjectionTarget:   target,
		FrozenRequirements: &frozen,
		AttemptPolicy:      exec.AttemptPolicy,
		StrictCacheControl: capabilities.StrictCacheControl(ctx),
	})
	if err := admission.Err(); err != nil {
		return NativePlan{}, fmt.Errorf("%w: %w", errNativeCandidateAdmission, err)
	}
	// Size the submitted call as-is: the plan reports downgrades without applying them.
	if eligibility != nil && !eligibility.Check(ctx, candidate, in.Call, catalogFacts).IsEligible {
		return NativePlan{}, fmt.Errorf("%w: %w", errNativeCandidateAdmission, aipapi.ErrAllCandidatesContextLimitExceeded)
	}
	// The backend is the single owner of these facts, so the plan never
	// derives a region or origin from configuration the plan can see.
	var cloudRegion, controlPlaneOrigin string
	if backend.NativeCloud != nil {
		cloudRegion, controlPlaneOrigin = backend.NativeCloud.Region, backend.NativeCloud.Origin
	}
	return NativePlan{
		BackendID:          candidate.Primary.Backend,
		Model:              candidate.Primary.Model,
		UpstreamModel:      candidate.Primary.WireModel(),
		CloudRegion:        cloudRegion,
		ControlPlaneOrigin: controlPlaneOrigin,
		Admission:          admission,
		EconomicRoute:      sdkbilling.AdmissionRouteFact{BackendInstanceID: candidate.Primary.Backend, BackendKind: backendKind},
	}, nil
}
