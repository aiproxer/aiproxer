package gemini

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// PreservesToolOutput certifies that this egress emits each completed
// canonical tool call as one functionCall part assembled from its own
// fragments, and never synthesizes a functionCall from non-tool events.
func (*Handler) PreservesToolOutput() bool { return true }

// Mount registers the Gemini generateContent-compatible handler on mux.
func Mount(mux *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
	cfg, err := DecodeConfig(opts.PluginCfg)
	if err != nil {
		return err
	}
	descriptors, err := RouteDescriptors(ID)
	if err != nil {
		return err
	}
	h := &Handler{
		Exec: opts.Exec, DefaultRouteSelector: opts.DefaultRoute,
		RoutePrefixes: routeselect.NewPrefixSet(opts.RoutePrefixes), MaxRequestBodyBytes: opts.MaxRequestBodyBytes,
		DecodeAdmission: opts.DecodeAdmission, TrafficPorts: opts.TrafficPorts,
		Log:                 diag.LoggerOrDefault(opts.Log),
		PreRequestKeepalive: opts.PreRequestKeepalive, HTTPHeaders: opts.HTTPHeaders,
		StreamKeepaliveInterval: opts.StreamKeepaliveInterval, Config: cfg,
	}
	if opts.ReportEgress != nil {
		opts.ReportEgress(h)
	}
	handler := frontendpipe.WithInferenceAdmission(h, WireErrors{}, func(path string) bool {
		_, _, ok := ParseGenerateContentPath(path)
		return ok
	})
	for _, descriptor := range descriptors {
		mux.Handle(descriptor.MountPattern, handler)
	}
	return nil
}
