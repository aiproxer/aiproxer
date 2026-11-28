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

// normalizeNativeRoutes snapshots the public contribution into the internal
// contract, validating malformed handlers and patterns before host build.
// Claim conflicts with frontend routes are checked later in stdhttp, still
// before the first mux mutation.
func normalizeNativeRoutes(routes []NativeRoute, allow bool) ([]httpcontract.NativeRoute, error) {
	if len(routes) == 0 {
		return nil, nil
	}
	if !allow {
		return nil, fmt.Errorf("aipruntime: Options.NativeRoutes requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
	}
	out := make([]httpcontract.NativeRoute, len(routes))
	for i, route := range routes {
		out[i] = httpcontract.NativeRoute{
			Method: route.Method, Pattern: route.Pattern, OwnerID: route.OwnerID,
			MaxBody: route.MaxBody, Handler: route.Handler,
		}
	}
	if _, err := httpcontract.ValidateNativeRoutes(out); err != nil {
		return nil, fmt.Errorf("aipruntime: %w", err)
	}
	return out, nil
}

// attachNativeRoutes admits and snapshots the public contribution before host
// construction; the mounted routes stay owned by the production options.
func attachNativeRoutes(prod *runtimebundle.ProductionOptions, routes []NativeRoute, verify NativeEnrollmentVerifier, caps config.CapabilitySet) error {
	if verify != nil && !caps.Has(config.CapabilityNativeBatch) {
		return fmt.Errorf("aipruntime: Options.NativeEnrollment requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
	}
	mounted, err := normalizeNativeRoutes(routes, caps.Has(config.CapabilityNativeBatch))
	if err != nil {
		return err
	}
	prod.NativeRoutes = mounted
	if verify != nil {
		prod.NativeEnrollment = func(settings yaml.Node, backendID, protocol string, candidates []string, now time.Time) (runtimebundle.NativeEnrollment, error) {
			value, err := verify(settings, backendID, protocol, candidates, now)
			return runtimebundle.NativeEnrollment(value), err
		}
	}
	return nil
}
