package runtimebundle

import (
	"net/http"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/infra/endpoint"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"gopkg.in/yaml.v3"
)

// NativeEnrollmentVerifier is a trusted composition hook, called only during
// generation preparation. The candidate slice contains secrets and is borrowed
// for the call. A zero result leaves the backend without native transport.
type NativeEnrollmentVerifier func(settings yaml.Node, backendID, protocol string, candidates []string, now time.Time) (NativeEnrollment, error)

// NativeEnrollment identifies the exact snapshot entry verified by the hook.
// Index is never used as an externally visible or durable identity.
type NativeEnrollment struct {
	Reference    string
	Origin       string
	Index        int
	Expires      time.Time
	Allows       func(method, path string) bool
	ScopeHeaders []string
}

func compileNativeBindings(settings yaml.Node, verify NativeEnrollmentVerifier, backends map[string]execbackend.Backend, snapshot pluginreg.HostCredentialSnapshot, client *http.Client, now time.Time) (map[string]nativeBinding, error) {
	out := make(map[string]nativeBinding)
	// A cloud backend publishes its own control-plane contract, so it needs no
	// enrollment hook: the backend already owns the credential it signs with.
	if err := compileCloudBindings(backends, client, now, out); err != nil {
		return nil, err
	}
	if verify == nil || settings.Kind == 0 {
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	for id, backend := range backends {
		if backend.NativePlanProtocol == "" || backend.NativePlanEndpoint == "" || backend.NativePlanOrigin == "" || backend.NativeCredentialRoot == "" {
			continue
		}
		keys := snapshot.Keys(backend.NativeCredentialRoot)
		value, err := verify(settings, id, backend.NativePlanProtocol, slices.Clone(keys), now)
		if err != nil {
			return nil, httpclient.ErrBoundBindingUnproven
		}
		if value.Reference == "" {
			continue
		}
		if value.Index < 0 || value.Index >= len(keys) || keys[value.Index] == "" || !now.Before(value.Expires) || value.Origin != backend.NativePlanOrigin {
			return nil, httpclient.ErrBoundBindingUnproven
		}
		origin, err := endpoint.ParseBaseURL(value.Origin)
		if err != nil || origin.Scheme() != "https" {
			return nil, httpclient.ErrBoundBindingUnproven
		}
		secret := keys[value.Index]
		scopeHeaders := slices.Clone(value.ScopeHeaders)
		header, credential := backend.NativeCredentialHeader, secret
		if header == "" {
			header, credential = "Authorization", "Bearer "+secret
		}
		scopeHeaders = append(scopeHeaders, header)
		requester, err := httpclient.NewBoundRequester(client, origin, func(r *http.Request) error {
			r.Header.Set(header, credential)
			return nil
		}, value.Allows, scopeHeaders...)
		if err != nil {
			return nil, httpclient.ErrBoundBindingUnproven
		}
		out[id] = nativeBinding{ref: value.Reference, expires: value.Expires, requester: requester}
	}
	return out, nil
}

// compileCloudBindings binds a backend that owns a cloud control plane. Its
// requester signs every request with the backend's own identity instead of a
// borrowed key, so the client credential never leaves the client boundary.
func compileCloudBindings(backends map[string]execbackend.Backend, client *http.Client, _ time.Time, out map[string]nativeBinding) error {
	for id, backend := range backends {
		cloud := backend.NativeCloud
		if cloud == nil {
			continue
		}
		// A half-published cloud contract is a composition error: a caller
		// could otherwise resolve a plan it cannot reach or sign.
		if cloud.Region == "" || cloud.Origin == "" || cloud.CredentialRef == "" || cloud.Sign == nil || cloud.Allows == nil {
			return httpclient.ErrBoundBindingUnproven
		}
		origin, err := endpoint.ParseBaseURL(cloud.Origin)
		if err != nil || !origin.Valid() || (origin.Scheme() != "https" && origin.Scheme() != "http") {
			return httpclient.ErrBoundBindingUnproven
		}
		sign, region, service := cloud.Sign, cloud.Region, cloud.Service
		requester, err := httpclient.NewOpaqueBoundRequester(client, origin, func(r *http.Request) error {
			return sign(r.Context(), r, service, region)
		}, cloud.Allows)
		if err != nil {
			return httpclient.ErrBoundBindingUnproven
		}
		// A static operator credential is bounded by the generation that
		// compiled it: a reload compiles a new binding and retires this one, so
		// the binding carries no separate expiry.
		out[id] = nativeBinding{ref: cloud.CredentialRef, expires: cloud.Expires, requester: requester}
	}
	return nil
}
