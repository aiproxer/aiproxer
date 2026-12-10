package aipruntime

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// IngressAdmission is the optional, caller-owned post-authentication admission
// hook shared by all HTTP generations. A nil hook admits all requests. On
// success the returned function (if any) releases the acquired occupancy;
// implementations must be memory-local and own bounded refusal observability.
type IngressAdmission func(context.Context, scope.PrincipalScopeView, IngressOperation) (release func(), err error)

// IngressOperation makes the two transport-lifetime operations nameable by
// closed modules, without exposing an internal package in Options.
type IngressOperation = usagelimit.IngressOperation

const (
	IngressInference                   = usagelimit.IngressInference
	IngressWebSocket                   = usagelimit.IngressWebSocket
	IngressAcceptanceCanonical         = usagelimit.IngressAcceptanceCanonical
	IngressAcceptanceDurableSubmission = usagelimit.IngressAcceptanceDurableSubmission
)

type (
	IngressAdmissionInput = usagelimit.IngressAdmissionInput
	IngressAcceptance     = usagelimit.IngressAcceptance
	IngressReceipt        = usagelimit.IngressReceipt
)

// StagedIngressAdmission exposes trusted source facts and a logical-use
// receipt. It is mutually exclusive with the legacy release-only port.
type StagedIngressAdmission func(context.Context, IngressAdmissionInput) (IngressReceipt, error)

func composeStagedIngressHTTP(ctx context.Context, cfg *config.Config, log *slog.Logger, in stdhttp.StandardHTTPInput) (http.Handler, error) {
	r := in.Security.GeoIP.Resolver
	if len(r.TrustedProxies) != 0 && r.Source != config.ClientIPSourceXForwardedFor && r.Source != config.ClientIPSourceForwarded {
		return nil, errors.New("aipruntime: staged ingress admission requires forwarded client resolution with trusted proxies")
	}
	return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
}
