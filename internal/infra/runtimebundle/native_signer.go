package runtimebundle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// ErrNativeSignerUnavailable means the resolved backend publishes no cloud
// signer for its verified binding. A caller that must sign fails closed rather
// than sending an unsigned control-plane or storage request.
var ErrNativeSignerUnavailable = fmt.Errorf("runtimebundle: backend publishes no native signer")

// NativeSigner signs one outbound native request with the identity the backend
// already owns. It is provider-neutral: the runtime never imports a cloud SDK.
type NativeSigner interface {
	SignNativeRequest(ctx context.Context, req *http.Request, service, region string) error
}

// NativeSignerProvider resolves a cloud signer from a composition root. The
// credentialRef is the verified binding's opaque reference, never a secret; a
// provider that does not own the backend returns ErrNativeSignerUnavailable so
// a later provider may still answer.
//
// The standard distribution does not use this list: the backends it ships
// declare their own signer, which this host prefers after the providers. The
// option exists for a composition that owns a cloud identity of its own.
type NativeSignerProvider interface {
	NativeSigner(ctx context.Context, backendID, credentialRef string) (NativeSigner, error)
}

// backendSigner adapts the signer function a backend declared to the runtime
// seam.
type backendSigner func(ctx context.Context, req *http.Request, service, region string) error

// SignNativeRequest implements NativeSigner.
func (s backendSigner) SignNativeRequest(ctx context.Context, req *http.Request, service, region string) error {
	return s(ctx, req, service, region)
}

// NativeSigner resolves the signer for this verified binding. Composition-root
// providers answer first; the generation's backend answers after them, because
// the backend is the owner of its own credential.
//
// The binding is checked before any provider runs, so a reload that retires it
// returns ErrNativeBindingGone instead of a stale signer.
func (h *Host) NativeSigner(ctx context.Context, backendID, credentialRef string) (NativeSigner, error) {
	if err := h.withNativeSigner(ctx, backendID, credentialRef, func(NativeSigner) error { return nil }); err != nil {
		return nil, err
	}
	return backendSigner(func(ctx context.Context, req *http.Request, service, region string) error {
		return h.withNativeSigner(ctx, backendID, credentialRef, func(signer NativeSigner) error {
			return signer.SignNativeRequest(ctx, req, service, region)
		})
	}), nil
}

func (h *Host) withNativeSigner(ctx context.Context, backendID, credentialRef string, use func(NativeSigner) error) error {
	if ctx == nil {
		return ErrNativeBindingGone
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lease, _, err := h.acquireNativeBinding(backendID, credentialRef)
	if err != nil {
		return err
	}
	defer lease.Release()
	// acquireNativeBinding has proved this immutable request plane.
	bundle, _ := lease.RequestPlane().(*GenerationBundle)
	var providers []NativeSignerProvider
	if h.process != nil && h.process.opts != nil {
		providers = h.process.opts.Production.NativeSignerProviders
	}
	for _, provider := range providers {
		if provider == nil {
			continue
		}
		signer, err := provider.NativeSigner(ctx, backendID, credentialRef)
		switch {
		case errors.Is(err, ErrNativeSignerUnavailable):
			continue
		case err != nil:
			return err
		case signer != nil:
			return use(signer)
		}
	}
	if bundle.execution.executor == nil {
		return ErrNativeSignerUnavailable
	}
	backend, ok := bundle.execution.executor.Backends[backendID]
	if !ok || backend.NativeCloud == nil || backend.NativeCloud.Sign == nil {
		return ErrNativeSignerUnavailable
	}
	return use(backendSigner(backend.NativeCloud.Sign))
}
