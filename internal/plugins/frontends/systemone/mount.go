package systemone

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// Mount registers System One behind the host's shared authentication boundary.
func Mount(mux *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
	cfg, err := DecodeConfig(opts.PluginCfg)
	if err != nil {
		return err
	}
	claims, err := RouteClaims(ID)
	if err != nil {
		return err
	}
	spec := handlerSpec(opts, cfg)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		frontendpipe.ServeHTTP(spec, w, r)
	})
	for _, claim := range claims {
		mux.Handle(claim.ServePattern, frontendpipe.WithInferenceAdmission(handler, WireErrors{}, nil))
	}
	return nil
}
