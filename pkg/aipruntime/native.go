package aipruntime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"gopkg.in/yaml.v3"
)

// CapabilityNativeBatch admits native data-plane route contributions and
// native_apis configuration from an Enterprise composition.
const CapabilityNativeBatch EnterpriseCapability = EnterpriseCapability(config.CapabilityNativeBatch)

// NativeRoute is one data-plane route served by an Enterprise native API
// adapter. The handler runs inside the existing data-plane auth, self-defense,
// body-limit, and access-log stack with the authenticated principal in its
// request context. MaxBody <= 0 uses the data-plane default.
//
// NativeRoute is inert in OSS: Build rejects a contribution unless
// CapabilityNativeBatch is declared, and an absent contribution mounts only
// native error stubs.
type NativeRoute struct {
	Method  string
	Pattern string
	OwnerID string
	MaxBody int64
	Handler http.Handler
}

// ErrNativeBindingGone means the active generation cannot prove the recorded scope.
var ErrNativeBindingGone = runtimebundle.ErrNativeBindingGone

// NativePlanRequest carries the authoritative selector and canonical facts for
// one native operation. It must be used with the authenticated request context.
type NativePlanRequest struct {
	Selector string
	Protocol string
	Endpoint string
	Call     aipapi.Call
}

// NativePlan records a no-send routing decision and opaque credential binding.
type NativePlan struct {
	BackendID     string
	CredentialRef string
	Model         string
	UpstreamModel string
	Protocol      string
	Admission     aipapi.CandidateAdmissionResult
	EconomicRoute sdkbilling.AdmissionRouteFact
	Unapplied     []string // optional candidate capabilities the native submission must account for
}

// NativeHTTPRequest describes one operation relative to the verified API origin.
type NativeHTTPRequest struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   io.Reader
}

// NativeRequester dispatches one operation per call. Callers must close a
// successful response body to release its generation lease.
//
// A transport refusal, timeout or cancellation is not proof of non-dispatch.
// Do not use these errors to retry a paid submission or release its funding.
type NativeRequester interface {
	Do(context.Context, NativeHTTPRequest) (*http.Response, error)
}

type nativeHost interface {
	PlanNative(context.Context, runtimebundle.NativePlanRequest) (runtimebundle.NativePlan, error)
	CheckNativeBinding(context.Context, string, string) error
	WithNativeAdmission(context.Context, string, string, func() error) error
	DoNativeOperation(context.Context, string, string, runtimebundle.NativeHTTPRequest) (*http.Response, error)
}

// PlanNative evaluates a native route against the already-leased generation
// without performing provider or connector I/O.
func (r *Runtime) PlanNative(ctx context.Context, in NativePlanRequest) (NativePlan, error) {
	if r == nil {
		return NativePlan{}, ErrNativeBindingGone
	}
	h, ok := r.serveHost.(nativeHost)
	if !ok {
		return NativePlan{}, ErrNativeBindingGone
	}
	plan, err := h.PlanNative(ctx, runtimebundle.NativePlanRequest(in))
	if err != nil {
		return NativePlan{}, err
	}
	var unapplied []string
	for _, capability := range plan.Admission.Capability.Downgraded {
		unapplied = append(unapplied, string(capability))
	}
	return NativePlan{
		Unapplied: unapplied,
		BackendID: plan.BackendID, CredentialRef: plan.CredentialRef,
		Model: plan.Model, UpstreamModel: plan.UpstreamModel, Protocol: in.Protocol,
		Admission: plan.Admission, EconomicRoute: plan.EconomicRoute,
	}, nil
}

// WithNativeAdmission checks an already-planned binding against the active
// generation and excludes publication until the durable intent write returns.
// NativeBindingRequirements must be configured. The callback must only write
// the durable intent, with no upstream or billing I/O.
func (r *Runtime) WithNativeAdmission(ctx context.Context, backendID, credentialRef string, writeIntent func() error) error {
	if r == nil {
		return ErrNativeBindingGone
	}
	h, ok := r.serveHost.(nativeHost)
	if !ok {
		return ErrNativeBindingGone
	}
	return h.WithNativeAdmission(ctx, backendID, credentialRef, writeIntent)
}

// NativeTransport resolves a verified binding without opening a connection.
// The returned requester rechecks that binding against the active generation
// on every operation, including after reload.
func (r *Runtime) NativeTransport(ctx context.Context, backendID, credentialRef string) (NativeRequester, error) {
	if r == nil {
		return nil, ErrNativeBindingGone
	}
	h, ok := r.serveHost.(nativeHost)
	if !ok {
		return nil, ErrNativeBindingGone
	}
	if err := h.CheckNativeBinding(ctx, backendID, credentialRef); err != nil {
		return nil, err
	}
	return boundNativeRequester{host: h, backendID: backendID, ref: credentialRef}, nil
}

type boundNativeRequester struct {
	host           nativeHost
	backendID, ref string
}

func (r boundNativeRequester) Do(ctx context.Context, in NativeHTTPRequest) (*http.Response, error) {
	return r.host.DoNativeOperation(ctx, r.backendID, r.ref, runtimebundle.NativeHTTPRequest(in))
}

// NativeEnrollmentVerifier verifies the generation's borrowed candidate credentials.
// Implementations must not retain, modify, or disclose the candidate secrets.
type NativeEnrollmentVerifier func(settings yaml.Node, backendID, protocol string, candidates []string, now time.Time) (NativeEnrollment, error)

// NativeBindingRequirements validates stored binding pairs without seeing
// credentials. Implementations must use available only within this call.
type NativeBindingRequirements func(context.Context, func(backendID, credentialRef string) bool) error

// NativeEnrollment selects a verified credential by candidate index. Only
// Reference is durable; it must change when the upstream scope changes.
type NativeEnrollment struct {
	Reference    string
	Origin       string
	Index        int
	Expires      time.Time
	Allows       func(method, path string) bool
	ScopeHeaders []string
}

// attachNativeRoutes admits and snapshots the public contribution before host
// construction, ahead of the mux's frontend conflict checks.
func attachNativeRoutes(prod *runtimebundle.ProductionOptions, opts Options, caps config.CapabilitySet) error {
	if !caps.Has(config.CapabilityNativeBatch) {
		switch {
		case opts.NativeEnrollment != nil:
			return fmt.Errorf("aipruntime: Options.NativeEnrollment requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
		case opts.NativeBindingRequirements != nil:
			return fmt.Errorf("aipruntime: Options.NativeBindingRequirements requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
		case len(opts.NativeRoutes) != 0:
			return fmt.Errorf("aipruntime: Options.NativeRoutes requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
		}
	}
	if len(opts.NativeRoutes) != 0 {
		mounted := make([]httpcontract.NativeRoute, len(opts.NativeRoutes))
		for i, route := range opts.NativeRoutes {
			mounted[i] = httpcontract.NativeRoute(route)
		}
		if _, err := httpcontract.ValidateNativeRoutes(mounted); err != nil {
			return fmt.Errorf("aipruntime: %w", err)
		}
		prod.NativeRoutes = mounted
	}
	prod.NativeBindingRequirements = runtimebundle.NativeBindingRequirements(opts.NativeBindingRequirements)
	if verify := opts.NativeEnrollment; verify != nil {
		prod.NativeEnrollment = func(settings yaml.Node, backendID, protocol string, candidates []string, now time.Time) (runtimebundle.NativeEnrollment, error) {
			value, err := verify(settings, backendID, protocol, candidates, now)
			return runtimebundle.NativeEnrollment(value), err
		}
	}
	return nil
}
