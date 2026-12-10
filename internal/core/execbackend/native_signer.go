package execbackend

import (
	"context"
	"net/http"
	"time"
)

// NativeSignerFn signs one outbound native request with the cloud identity the
// backend already owns. Service and region are the caller's signed facts, never
// re-derived from the request. An implementation that needs a payload hash
// must declare the header the transport reads before it sends the request.
type NativeSignerFn func(ctx context.Context, req *http.Request, service, region string) error

// NativeCloudFacts is a backend's own cloud control-plane contract. The
// backend's owner supplies every fact, so the runtime never imports a cloud
// SDK and never derives a region, origin, or credential from configuration it
// can see.
type NativeCloudFacts struct {
	// Region is the credential-scope region a plan reports and a signer signs.
	// It is part of the native contract: a client request naming another region
	// is refused rather than retargeted.
	Region string
	// Origin is the absolute base URL the control-plane client addresses,
	// exactly as the backend's owner configured it.
	Origin string
	// Service is the cloud service name a signer uses (for AWS, the SigV4
	// service). Empty means the signer's own default.
	Service string
	// CredentialRef is the durable, non-secret identity of the credential scope
	// this backend signed for. It is the binding a durable job records, so it
	// must change whenever the underlying credential changes.
	CredentialRef string
	// Expires bounds the binding's lifetime. Zero means the credential is valid
	// for the generation that compiled it, which is how a static operator
	// credential behaves: a reload that changes it retires the binding.
	Expires time.Time
	// Sign applies the backend's owned identity to one outbound request.
	Sign NativeSignerFn
	// Allows reports the operations this binding may dispatch. Nil refuses
	// every operation, so a misconfigured binding cannot send anything.
	Allows func(method, path string) bool
}
