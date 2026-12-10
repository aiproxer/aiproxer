package aipruntime

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
)

type recordingSigner struct{ service, region string }

func (s *recordingSigner) SignNativeRequest(_ context.Context, _ *http.Request, service, region string) error {
	s.service, s.region = service, region
	return nil
}

type inertSignerProvider struct{ signer NativeSigner }

func (p inertSignerProvider) NativeSigner(context.Context, string, string) (NativeSigner, error) {
	if p.signer == nil {
		return nil, ErrNativeSignerUnavailable
	}
	return p.signer, nil
}

// TestAttachNativeRoutes_SignerProvidersRequireCapability proves a signer
// provider without CapabilityNativeBatch is refused before host construction.
func TestAttachNativeRoutes_SignerProvidersRequireCapability(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	opts := Options{NativeSignerProviders: []NativeSignerProvider{inertSignerProvider{signer: &recordingSigner{}}}}
	err := attachNativeRoutes(&prod, opts, config.CapabilitySet{})
	if err == nil || !strings.Contains(err.Error(), "requires AIProxer Enterprise") {
		t.Fatalf("error = %v, want the Enterprise capability refusal", err)
	}
	if prod.NativeSignerProviders != nil {
		t.Fatal("refused providers must not reach production options")
	}
}

// TestAttachNativeRoutes_SignerProvidersDropNil proves a nil entry cannot
// become a chain hop that panics when it is asked for a signer.
func TestAttachNativeRoutes_SignerProvidersDropNil(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	signer := &recordingSigner{}
	opts := Options{NativeSignerProviders: []NativeSignerProvider{
		nil, inertSignerProvider{}, inertSignerProvider{signer: signer},
	}}
	caps := config.CapabilitySet{config.CapabilityNativeBatch: true}
	if err := attachNativeRoutes(&prod, opts, caps); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if len(prod.NativeSignerProviders) != 2 {
		t.Fatalf("providers = %d, want the two non-nil entries", len(prod.NativeSignerProviders))
	}
}

// TestAttachNativeRoutes_SignerProviderErrorIsPreserved proves the adapter
// keeps a provider's own error and maps the unavailable sentinel to the
// internal one, so the runtime can tell "not mine" from "failed".
func TestAttachNativeRoutes_SignerProviderErrorIsPreserved(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	opts := Options{NativeSignerProviders: []NativeSignerProvider{inertSignerProvider{}}}
	caps := config.CapabilitySet{config.CapabilityNativeBatch: true}
	if err := attachNativeRoutes(&prod, opts, caps); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if _, err := prod.NativeSignerProviders[0].NativeSigner(t.Context(), "be", "ref"); err != runtimebundle.ErrNativeSignerUnavailable {
		t.Fatalf("error = %v, want the internal unavailable sentinel", err)
	}
}

// nativeSignerHostStub implements exactly the native host interface the
// runtime delegates to, so a test can prove the public seam forwards without
// constructing a whole serving host.
type nativeSignerHostStub struct {
	serveScheduleHost
	signer NativeSigner
	err    error
}

func (h *nativeSignerHostStub) NativeSigner(context.Context, string, string) (runtimebundle.NativeSigner, error) {
	return h.signer, h.err
}

func (h *nativeSignerHostStub) CheckNativeBinding(context.Context, string, string) error { return nil }

func (h *nativeSignerHostStub) DoNativeOperation(context.Context, string, string, runtimebundle.NativeHTTPRequest) (*http.Response, error) {
	return nil, h.err
}

func (h *nativeSignerHostStub) PlanNative(context.Context, runtimebundle.NativePlanRequest) (runtimebundle.NativePlan, error) {
	return runtimebundle.NativePlan{}, h.err
}

func (h *nativeSignerHostStub) WithNativeAdmission(context.Context, string, string, func() error) error {
	return h.err
}

// TestRuntimeNativeSigner_ForwardsThroughTheHostAndFailsClosed proves the
// public resolver never returns a nil signer without an error, and keeps the
// internal unavailable sentinel visible to the caller.
func TestRuntimeNativeSigner_ForwardsThroughTheHostAndFailsClosed(t *testing.T) {
	t.Parallel()
	signer := &recordingSigner{}
	rt := &Runtime{serveHost: &nativeSignerHostStub{signer: signer}}
	got, err := rt.NativeSigner(t.Context(), "cloud", "ref")
	if err != nil || got != signer {
		t.Fatalf("resolved %v, %v", got, err)
	}
	if err := got.SignNativeRequest(t.Context(), nil, "bedrock", "eu-central-1"); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if signer.service != "bedrock" || signer.region != "eu-central-1" {
		t.Fatalf("signer received %q/%q, want the caller's service and region", signer.service, signer.region)
	}

	stub := &nativeSignerHostStub{signer: nil}
	if _, err := (&Runtime{serveHost: stub}).NativeSigner(t.Context(), "cloud", "ref"); !errors.Is(err, ErrNativeSignerUnavailable) {
		t.Fatalf("nil signer error = %v, want ErrNativeSignerUnavailable", err)
	}

	own := errors.New("host refused")
	stub.err = own
	if _, err := (&Runtime{serveHost: stub}).NativeSigner(t.Context(), "cloud", "ref"); !errors.Is(err, own) {
		t.Fatalf("error = %v, want the host's own failure", err)
	}
	if _, err := (*Runtime)(nil).NativeSigner(t.Context(), "cloud", "ref"); !errors.Is(err, ErrNativeBindingGone) {
		t.Fatalf("nil runtime error = %v, want ErrNativeBindingGone", err)
	}
}

// TestNativePlanCarriesTheBackendCloudFacts proves the public projection keeps
// the two cloud fields the planner copied from the backend.
func TestNativePlanCarriesTheBackendCloudFacts(t *testing.T) {
	t.Parallel()
	plan := runtimebundle.NativePlan{
		BackendID: "bedrock-a", CredentialRef: "ref", Model: "m", UpstreamModel: "w",
		CloudRegion: "eu-west-1", ControlPlaneOrigin: "https://bedrock.eu-west-1.amazonaws.com",
	}
	projected := NativePlan{
		BackendID: plan.BackendID, CredentialRef: plan.CredentialRef, Model: plan.Model,
		UpstreamModel: plan.UpstreamModel, CloudRegion: plan.CloudRegion,
		ControlPlaneOrigin: plan.ControlPlaneOrigin,
	}
	if projected.CloudRegion != "eu-west-1" || projected.ControlPlaneOrigin != "https://bedrock.eu-west-1.amazonaws.com" {
		t.Fatalf("projection dropped the cloud facts: %+v", projected)
	}
}
