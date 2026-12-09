package stdhttp

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/reqbody"
)

// TestRequestPayloadLimits_DefaultsStayAligned prevents the documented
// unset-config default from drifting between the config budget, the ingress
// handler fallback, and the connector runtime policy projection.
func TestRequestPayloadLimits_DefaultsStayAligned(t *testing.T) {
	t.Parallel()

	const want int64 = 32 << 20
	unset := config.ServerConfig{}
	if got := unset.EffectiveMaxRequestBodyBytesForBudget(); got != want {
		t.Fatalf("config budget default = %d, want %d", got, want)
	}
	if got := reqbody.DefaultMaxBytes; got != want {
		t.Fatalf("reqbody default = %d, want %d", got, want)
	}
	if got := frontendpipe.MaxBodyLimit(0); got != want {
		t.Fatalf("frontendpipe unset limit = %d, want %d", got, want)
	}
}
