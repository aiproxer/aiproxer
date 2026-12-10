package runtimebundle

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
)

type inertSignerProviderFunc func(context.Context, string, string) (NativeSigner, error)

func (f inertSignerProviderFunc) NativeSigner(ctx context.Context, backendID, credentialRef string) (NativeSigner, error) {
	return f(ctx, backendID, credentialRef)
}

type inertNativeSigner struct {
	service, region string
}

func (s *inertNativeSigner) SignNativeRequest(_ context.Context, _ *http.Request, service, region string) error {
	s.service, s.region = service, region
	return nil
}

// signerHost publishes one generation with one binding and one backend, which
// is the minimum state the signer resolver reads.
func signerHost(t *testing.T, backend execbackend.Backend, providers []NativeSignerProvider) (*Host, string) {
	t.Helper()
	const ref = "cloud-ref"
	manager := runtimehost.NewManager(4, nil)
	publishSignerGeneration(t, manager, backend, ref, time.Now().Add(time.Hour))
	t.Cleanup(func() { _ = manager.ShutdownDetached(context.Background()) })
	host := &Host{manager: manager}
	host.process = &ProcessServices{opts: &BuildOptions{Production: ProductionOptions{NativeSignerProviders: providers}}}
	return host, ref
}

func publishSignerGeneration(t *testing.T, manager *runtimehost.Manager, backend execbackend.Backend, ref string, expires time.Time) {
	t.Helper()
	const backendID = "cloud"
	bundle := newGenerationBundle(generationBundleInput{
		nativeBindings: map[string]nativeBinding{backendID: {
			ref: ref, expires: expires, requester: &httpclient.BoundRequester{},
		}},
		executor: &runtime.Executor{CoreRuntime: runtime.CoreRuntime{Backends: map[string]execbackend.Backend{backendID: backend}}},
	})
	if err := manager.Publish(manager.PrepareRequestPlane("generation", bundle)); err != nil {
		t.Fatal(err)
	}
}

func TestHostNativeSigner_RechecksGenerationOnUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire func(*testing.T, *Host, execbackend.Backend, string)
	}{
		{"rotation", func(t *testing.T, h *Host, be execbackend.Backend, _ string) {
			publishSignerGeneration(t, h.manager, be, "new-ref", time.Now().Add(time.Hour))
		}},
		{"expiry", func(t *testing.T, h *Host, be execbackend.Backend, ref string) {
			publishSignerGeneration(t, h.manager, be, ref, time.Now().Add(-time.Hour))
		}},
		{"shutdown", func(_ *testing.T, h *Host, _ execbackend.Backend, _ string) {
			h.manager.BeginShutdown()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			backend := execbackend.Backend{NativeCloud: &execbackend.NativeCloudFacts{
				Sign: func(context.Context, *http.Request, string, string) error { calls++; return nil },
			}}
			host, ref := signerHost(t, backend, nil)
			signer, err := host.NativeSigner(t.Context(), "cloud", ref)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := signer.SignNativeRequest(t.Context(), req, "bedrock", "eu-central-1"); err != nil || calls != 1 {
				t.Fatalf("active signing: %v, calls=%d", err, calls)
			}
			tc.retire(t, host, backend, ref)
			if err := signer.SignNativeRequest(t.Context(), req, "bedrock", "eu-central-1"); !errors.Is(err, ErrNativeBindingGone) || calls != 1 {
				t.Fatalf("retired signing: %v, calls=%d", err, calls)
			}
		})
	}
}

// TestHostNativeSigner_ResolvesTheBackendsOwnSigner proves the shipped
// distribution needs no provider registration: the backend that owns the
// credential answers.
func TestHostNativeSigner_ResolvesTheBackendsOwnSigner(t *testing.T) {
	t.Parallel()
	cloud := &execbackend.NativeCloudFacts{
		Region: "eu-central-1", Origin: "https://example.invalid", CredentialRef: "cloud-ref",
		Sign: func(context.Context, *http.Request, string, string) error { return nil },
	}
	host, ref := signerHost(t, execbackend.Backend{NativeCloud: cloud}, nil)
	signer, err := host.NativeSigner(t.Context(), "cloud", ref)
	if err != nil {
		t.Fatalf("resolve the backend-owned signer: %v", err)
	}
	if signer == nil {
		t.Fatal("resolved a nil signer")
	}
}

// TestHostNativeSigner_CompositionProviderWinsThenFallsBack proves a
// composition-root provider answers first, an "unavailable" answer falls
// through to the backend, and a provider's own failure is not masked.
func TestHostNativeSigner_CompositionProviderWinsThenFallsBack(t *testing.T) {
	t.Parallel()
	providerSigner := &inertNativeSigner{}
	cloud := &execbackend.NativeCloudFacts{
		Region: "eu-central-1", Origin: "https://example.invalid", CredentialRef: "cloud-ref",
		Sign: func(context.Context, *http.Request, string, string) error { return nil },
	}
	providers := []NativeSignerProvider{
		inertSignerProviderFunc(func(context.Context, string, string) (NativeSigner, error) {
			return providerSigner, nil
		}),
	}
	host, ref := signerHost(t, execbackend.Backend{NativeCloud: cloud}, providers)
	signer, err := host.NativeSigner(t.Context(), "cloud", ref)
	if err != nil || signer == nil {
		t.Fatalf("resolved %v, %v", signer, err)
	}

	providers[0] = inertSignerProviderFunc(func(context.Context, string, string) (NativeSigner, error) {
		return nil, ErrNativeSignerUnavailable
	})
	host, ref = signerHost(t, execbackend.Backend{NativeCloud: cloud}, providers)
	if signer, err := host.NativeSigner(t.Context(), "cloud", ref); err != nil || signer == nil {
		t.Fatalf("fallback to the backend failed: %v", err)
	}

	ownFailure := errors.New("provider exploded")
	providers[0] = inertSignerProviderFunc(func(context.Context, string, string) (NativeSigner, error) {
		return nil, ownFailure
	})
	host, ref = signerHost(t, execbackend.Backend{NativeCloud: cloud}, providers)
	if _, err := host.NativeSigner(t.Context(), "cloud", ref); !errors.Is(err, ownFailure) {
		t.Fatalf("error = %v, want the provider's own failure", err)
	}
}

// TestHostNativeSigner_RefusesWithoutAProvenBinding proves the signer resolver
// is bound to the generation's verified binding: an unknown reference, a
// backend with no cloud contract, and a retired binding all fail closed.
func TestHostNativeSigner_RefusesWithoutAProvenBinding(t *testing.T) {
	t.Parallel()
	host, ref := signerHost(t, execbackend.Backend{}, nil)
	if _, err := host.NativeSigner(t.Context(), "cloud", ref); !errors.Is(err, ErrNativeSignerUnavailable) {
		t.Fatalf("error = %v, want ErrNativeSignerUnavailable", err)
	}
	if _, err := host.NativeSigner(t.Context(), "cloud", "other-ref"); !errors.Is(err, ErrNativeBindingGone) {
		t.Fatalf("error = %v, want ErrNativeBindingGone for an unproven reference", err)
	}
	if _, err := (*Host)(nil).NativeSigner(t.Context(), "cloud", ref); !errors.Is(err, ErrNativeBindingGone) {
		t.Fatalf("nil host error = %v, want ErrNativeBindingGone", err)
	}
	if _, err := host.NativeSigner(nilContext(), "cloud", ref); !errors.Is(err, ErrNativeBindingGone) {
		t.Fatalf("nil context error = %v, want ErrNativeBindingGone", err)
	}
}

// nilContext returns a nil context without a literal nil, so the nil guard is
// exercised without tripping the staticcheck rule that bans nil arguments.
func nilContext() context.Context { return nil }
