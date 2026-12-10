package openairesponses

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func (h *Handler) PreservesToolOutput() bool {
	return h.Config.NamespaceTools == namespaceToolPolicyReject
}

// Mount registers the OpenAI Responses API handler on mux.
func Mount(mux *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
	cfg, err := DecodeConfig(opts.PluginCfg)
	if err != nil {
		return err
	}
	claims, err := RouteClaims(ID)
	if err != nil {
		return err
	}
	store := opts.ContinuationStore
	if store == nil {
		store = aipcont.NewMemoryStore()
	}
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
		ContinuationStore:       store,
		NativeResponsesSeam:     opts.NativeResponsesSeam,
	}
	if opts.ReportEgress != nil {
		opts.ReportEgress(handler)
	}
	for _, claim := range claims {
		var mounted http.Handler = handler
		switch claim.Kind {
		case RouteOperationCancel:
			mounted = httpcontract.ControlRoute(mounted)
		case RouteOperationCreate:
			mounted = frontendpipe.WithInferenceAdmission(mounted, responsesWire{}, nil)
		}
		mux.Handle(claim.ServePattern, mounted)
	}
	return nil
}
