package openailegacy

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func (*Handler) PreservesToolOutput() bool { return true }

// Mount registers the legacy OpenAI chat completions handler on mux.
func Mount(mux *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
	cfg, err := DecodeConfig(opts.PluginCfg)
	if err != nil {
		return err
	}
	claims, err := RouteClaims(ID)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		handler := &Handler{
			Exec:                    opts.Exec,
			PrefixReuse:             httpcontract.PrefixReuseMountFromContext(opts.GenerationContext),
			DefaultRouteSelector:    opts.DefaultRoute,
			RoutePrefixes:           routeselect.NewPrefixSet(opts.RoutePrefixes),
			MaxRequestBodyBytes:     opts.MaxRequestBodyBytes,
			DecodeAdmission:         opts.DecodeAdmission,
			Log:                     diag.LoggerOrDefault(opts.Log),
			TrafficPorts:            opts.TrafficPorts,
			PreRequestKeepalive:     opts.PreRequestKeepalive,
			HTTPHeaders:             opts.HTTPHeaders,
			StreamKeepaliveInterval: opts.StreamKeepaliveInterval,
			Config:                  cfg,
		}
		if opts.ReportEgress != nil {
			opts.ReportEgress(handler)
		}
		mux.Handle(claim.ServePattern, frontendpipe.WithInferenceAdmission(handler, frontendpipe.OpenAIWire{}, nil))
	}
	return nil
}
