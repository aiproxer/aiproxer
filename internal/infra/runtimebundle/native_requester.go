package runtimebundle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
)

// ErrNativeBindingGone means the active generation cannot prove the recorded binding.
var ErrNativeBindingGone = errors.New("runtimebundle: recorded native binding no longer available")

// CheckNativeBinding verifies availability without retaining a generation.
func (h *Host) CheckNativeBinding(ctx context.Context, backendID, ref string) error {
	if ctx == nil {
		return ErrNativeBindingGone
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lease, _, err := h.acquireNativeBinding(backendID, ref)
	if err != nil {
		return err
	}
	lease.Release()
	return nil
}

// nativeBinding is the verified transport for one backend in a generation.
type nativeBinding struct {
	ref       string
	expires   time.Time
	requester *httpclient.BoundRequester
}

// valid reports whether this generation can still prove the binding. A zero
// expiry means the binding is bounded by the generation itself, which is how a
// backend-owned static credential behaves: a reload compiles a new binding and
// retires this one. Every enrollment binding carries a real lease expiry, so
// nothing that can expire is relaxed.
func (b nativeBinding) valid(ref string, now time.Time) bool {
	return ref != "" && b.ref == ref && b.requester != nil &&
		(b.expires.IsZero() || now.Before(b.expires))
}

// DoNativeOperation resolves the credential on each operation, not when a
// long-lived requester is constructed. Only an open response retains a lease.
func (h *Host) DoNativeOperation(ctx context.Context, backendID, ref string, in NativeHTTPRequest) (*http.Response, error) {
	lease, binding, err := h.acquireNativeBinding(backendID, ref)
	if err != nil {
		return nil, err
	}
	retained := false
	defer func() {
		if !retained {
			lease.Release()
		}
	}()
	resp, err := binding.requester.Do(ctx, in)
	if err != nil {
		return nil, err
	}
	resp.Body = bindNativeOperationBody(resp.Body, lease.Release)
	retained = true
	return resp, nil
}

func (h *Host) acquireNativeBinding(backendID, ref string) (*runtimehost.Lease, nativeBinding, error) {
	if h == nil || h.manager == nil {
		return nil, nativeBinding{}, ErrNativeBindingGone
	}
	lease, ok := h.manager.Acquire()
	if !ok {
		return nil, nativeBinding{}, ErrNativeBindingGone
	}
	if bundle, ok := lease.RequestPlane().(*GenerationBundle); ok && bundle != nil {
		binding := bundle.execution.nativeBindings[backendID]
		if binding.valid(ref, time.Now()) {
			return lease, binding, nil
		}
	}
	lease.Release()
	return nil, nativeBinding{}, ErrNativeBindingGone
}

type NativeHTTPRequest = httpclient.BoundRequest

// nativeOperationBody keeps the operation's generation alive until the
// caller closes the response, including after a successful EOF.
type nativeOperationBody struct {
	body      io.ReadCloser
	closeOnce func() error
}

func bindNativeOperationBody(body io.ReadCloser, release func()) *nativeOperationBody {
	return &nativeOperationBody{
		body: body,
		closeOnce: sync.OnceValue(func() error {
			defer release()
			return body.Close()
		}),
	}
}

func (b *nativeOperationBody) Read(p []byte) (int, error) { return b.body.Read(p) }
func (b *nativeOperationBody) Close() error               { return b.closeOnce() }
