package aipruntime

import (
	"context"
	"fmt"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// NativeResponsesOperation names the Responses lifecycle operation a delegate
// is asked to serve. Only the two values below exist; no provider-specific
// operation name reaches the seam.
type NativeResponsesOperation = aipsdk.NativeResponsesSeamOperation

const (
	// NativeResponsesOperationCreate is a create the owner hands to the
	// delegate before canonical decode.
	NativeResponsesOperationCreate = aipsdk.NativeResponsesSeamOperationCreate
	// NativeResponsesOperationCancel is the cancellation of one proxy-issued
	// background response identifier.
	NativeResponsesOperationCancel = aipsdk.NativeResponsesSeamOperationCancel
)

// NativeResponsesRequest carries the request-scoped facts the Responses owner
// already resolved. It never carries prompt or result content.
type NativeResponsesRequest struct {
	// Operation is the lifecycle operation being served.
	Operation NativeResponsesOperation
	// ResponseID is set for Cancel and empty for Create.
	ResponseID string
	// DefaultRouteSelector is the owner's configured default route.
	DefaultRouteSelector string
	// RoutePrefixes are the backend route-selector prefixes the owner accepts.
	RoutePrefixes []string
	// MaxBodyBytes is the owner's effective inbound body cap.
	MaxBodyBytes int64
}

// NativeResponsesDelegate serves provider-owned Responses lifecycle operations
// from the Responses owner that already claims the path. It runs after
// transport authentication and body bounds and before canonical decode,
// candidate gates, and the wire fast path.
//
// ServeResponses returns true when it wrote the response. A false return leaves
// the request untouched, so the owner proceeds exactly as it would without the
// seam. Implementations are never installed without CapabilityNativeBatch.
type NativeResponsesDelegate interface {
	ServeResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, in NativeResponsesRequest) bool
}

// attachNativeResponsesDelegate admits the optional delegate before host
// construction, applying the phase 1 capability rule: a contribution without
// CapabilityNativeBatch is refused, and a typed-nil delegate is named before
// any I/O.
func attachNativeResponsesDelegate(prod *runtimebundle.ProductionOptions, opts Options, caps config.CapabilitySet) error {
	if opts.NativeResponsesDelegate == nil {
		return nil
	}
	if !caps.Has(config.CapabilityNativeBatch) {
		return fmt.Errorf("aipruntime: Options.NativeResponsesDelegate requires AIProxer Enterprise (capability %q)", config.CapabilityNativeBatch)
	}
	if isNilValue(opts.NativeResponsesDelegate) {
		return fmt.Errorf("aipruntime: Options.NativeResponsesDelegate is typed-nil")
	}
	prod.NativeResponsesSeam = nativeResponsesCarrier{delegate: opts.NativeResponsesDelegate}
	return nil
}

// nativeResponsesCarrier adapts the public Enterprise seam to the SDK carrier
// type, so aipsdk never imports an Enterprise package.
type nativeResponsesCarrier struct{ delegate NativeResponsesDelegate }

func (c nativeResponsesCarrier) ServeNativeResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, in aipsdk.NativeResponsesSeamRequest) bool {
	return c.delegate.ServeResponses(ctx, w, r, NativeResponsesRequest{
		Operation:            in.Operation,
		ResponseID:           in.ResponseID,
		DefaultRouteSelector: in.DefaultRouteSelector,
		RoutePrefixes:        in.RoutePrefixes,
		MaxBodyBytes:         in.MaxBodyBytes,
	})
}
