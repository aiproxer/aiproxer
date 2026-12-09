package stdhttp

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func wrapDiagnostics(cfg *config.Config, next http.Handler) http.Handler {
	if cfg == nil {
		return httpcontract.ControlRoute(diag.WrapDiagnosticsProtect("", next))
	}
	return httpcontract.ControlRoute(diag.WrapDiagnosticsProtectHeaders(cfg.Diagnostics.SharedSecret, cfg.HTTPHeaders.Effective().DiagnosticsSecret, next))
}
