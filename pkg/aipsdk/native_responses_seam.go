package aipsdk

import (
	"context"
	"net/http"
)

// NativeResponsesSeamOperation names the Responses lifecycle operation an owner
// asks a native delegate to serve. Only the two values below exist, so no
// provider-specific operation name reaches the seam.
type NativeResponsesSeamOperation string

const (
	// NativeResponsesSeamOperationCreate is a create the owner hands to the
	// delegate before canonical decode. The delegate decides whether the body
	// describes provider-owned background work.
	NativeResponsesSeamOperationCreate NativeResponsesSeamOperation = "create"
	// NativeResponsesSeamOperationCancel is the cancellation of one
	// proxy-issued background response identifier.
	NativeResponsesSeamOperationCancel NativeResponsesSeamOperation = "cancel"
)

// NativeResponsesSeamRequest carries the request-scoped facts a Responses
// owner already resolved before handing the request to a native delegate. It
// never carries prompt or result content.
type NativeResponsesSeamRequest struct {
	// Operation is the lifecycle operation being served.
	Operation NativeResponsesSeamOperation
	// ResponseID is set for Cancel and empty for Create.
	ResponseID string
	// DefaultRouteSelector is the owner's configured default route.
	DefaultRouteSelector string
	// RoutePrefixes are the backend route-selector prefixes the owner accepts.
	RoutePrefixes []string
	// MaxBodyBytes is the owner's effective inbound body cap.
	MaxBodyBytes int64
}

// NativeResponsesSeamCarrier lets an Enterprise composition hand a Responses
// lifecycle delegate to a frontend mount without the SDK depending on the
// Enterprise package that implements it.
//
// ServeNativeResponses runs after transport authentication and body bounds and
// before canonical decode, candidate gates, and the wire fast path. It returns
// true when it wrote the response; false leaves the request untouched so the
// owner proceeds with ordinary inference.
type NativeResponsesSeamCarrier interface {
	ServeNativeResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, in NativeResponsesSeamRequest) bool
}
