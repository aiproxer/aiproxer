package aipruntime

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type inertNativeAuthProvider struct{ name string }

func (inertNativeAuthProvider) Authenticate(context.Context, http.ResponseWriter, *http.Request) (httpauth.AuthenticationResult, error) {
	return httpauth.AuthenticationResult{Type: httpauth.TypeContinue}, nil
}

// TestAttachNativeRoutes_AuthProvidersRequireCapability proves a native
// authenticator without CapabilityNativeBatch is refused before host construction,
// so an OSS binary cannot publish a terminal native auth surface.
func TestAttachNativeRoutes_AuthProvidersRequireCapability(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	opts := Options{NativeAuthProviders: []httpauth.Provider{inertNativeAuthProvider{}}}
	err := attachNativeRoutes(&prod, opts, config.CapabilitySet{})
	if err == nil || !strings.Contains(err.Error(), "requires AIProxer Enterprise") {
		t.Fatalf("error = %v, want the Enterprise capability refusal", err)
	}
	if prod.NativeAuthProviders != nil {
		t.Fatal("refused authenticators must not reach production options")
	}
}

func TestAttachNativeRoutes_AuthProvidersSnapshot(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	first := inertNativeAuthProvider{name: "first"}
	second := inertNativeAuthProvider{name: "second"}
	opts := Options{NativeAuthProviders: []httpauth.Provider{first, second}}
	if err := attachNativeRoutes(&prod, opts, config.CapabilitySet{config.CapabilityNativeBatch: true}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	opts.NativeAuthProviders[0], opts.NativeAuthProviders[1] = second, first
	if !slices.Equal(prod.NativeAuthProviders, []httpauth.Provider{first, second}) {
		t.Fatalf("providers %v, want the original order", prod.NativeAuthProviders)
	}
}

// TestAttachNativeRoutes_MatchPredicateCarried proves the public Match predicate
// reaches the production route snapshot, so a shadowing subtree keeps its
// frontend delegation after the public struct conversion.
func TestAttachNativeRoutes_MatchPredicateCarried(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	keep := func(*http.Request) bool { return true }
	opts := Options{NativeRoutes: []NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1beta/models/", OwnerID: "nativebatch-gemini",
		Match: keep, Handler: http.NotFoundHandler(),
	}}}
	if err := attachNativeRoutes(&prod, opts, config.CapabilitySet{config.CapabilityNativeBatch: true}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if len(prod.NativeRoutes) != 1 || prod.NativeRoutes[0].Match == nil {
		t.Fatalf("production routes = %+v, want the Match predicate carried", prod.NativeRoutes)
	}
}

// TestAttachNativeRoutes_AuthProvidersEmptyIsInert proves an empty list changes nothing.
func TestAttachNativeRoutes_AuthProvidersEmptyIsInert(t *testing.T) {
	t.Parallel()
	prod := runtimebundle.ProductionOptions{}
	if err := attachNativeRoutes(&prod, Options{}, config.CapabilitySet{}); err != nil {
		t.Fatalf("attach empty: %v", err)
	}
	if prod.NativeAuthProviders != nil {
		t.Fatal("empty list must not reach production options")
	}
}
