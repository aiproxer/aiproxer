package runtimebundle

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/config"
	mgmtreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"
)

func prepareHostAdmission(cfg *config.Config, log *slog.Logger, ps *ProcessServices, factory hostadmission.Factory, validatePolicy bool) (hostadmission.Hooks, error) {
	if factory == nil || !cfg.HostAdmissionConfigured() && !validatePolicy {
		return hostadmission.Hooks{}, nil
	}
	geo, err := config.CompileGeoIP(cfg.Access.GeoIP)
	if err != nil {
		return hostadmission.Hooks{}, err
	}
	handler, level := cfg.EffectiveAuthForAudit()
	input := hostadmission.Input{
		Authenticated: handler != "local_noop" && level != "none",
		Settings:      httpcontract.CloneYAMLNode(cfg.HostAdmission), RuntimePolicy: httpcontract.CloneYAMLNode(cfg.RuntimePolicy), Log: log,
		ClientIPSource: string(geo.ClientIPSource()), TrustedProxies: geo.TrustedProxies(),
	}
	if ps.Metrics != nil && ps.Metrics.Registry != nil {
		input.Metrics = ps.Metrics.Registry
	}
	admission, err := factory(input)
	if admission.Close != nil {
		ps.closers = append(ps.closers, admission.Close)
	}
	if err == nil && admission.Listener != nil && admission.HTTP == nil {
		return hostadmission.Hooks{}, errors.New("runtimebundle: listener admission requires a control-aware HTTP attachment")
	}
	if err == nil && (cfg.RuntimePolicyConfigured() != (admission.PreparePolicy != nil) || (admission.PreparePolicy != nil) != (admission.BindPolicyCommands != nil)) {
		return hostadmission.Hooks{}, errors.New("runtimebundle: process policy requires paired attachment hooks")
	}
	if err == nil && cfg.RuntimePolicyConfigured() {
		err = mgmtreload.RequirePolicyManagement(cfg)
	}
	return admission, err
}

func withHostAdmission(compose HandlerComposer, wrap func(http.Handler) http.Handler) HandlerComposer {
	if wrap == nil {
		return compose
	}
	return func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
		in.HostAdmission = wrap
		return compose(ctx, cfg, log, in)
	}
}
