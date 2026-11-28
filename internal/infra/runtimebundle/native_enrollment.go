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
	if verify == nil || settings.Kind == 0 {
		return nil, nil
	}
	out := make(map[string]nativeBinding)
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
		requester, err := httpclient.NewBoundRequester(client, origin, func(r *http.Request) error {
			r.Header.Set("Authorization", "Bearer "+secret)
			return nil
		}, value.Allows, value.ScopeHeaders...)
		if err != nil {
			return nil, httpclient.ErrBoundBindingUnproven
		}
		out[id] = nativeBinding{ref: value.Reference, expires: value.Expires, requester: requester}
	}
	return out, nil
}
