package anthropic_test

import (
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestNew_nativeOfficialOriginAdvertisesAutomaticCacheControl(t *testing.T) {
	t.Parallel()
	for _, baseURL := range []string{anthropic.DefaultBaseURL, anthropic.DefaultBaseURL + "/"} {
		be := anthropic.New(anthropic.Config{BaseURL: baseURL, APIKey: "k"})
		if _, ok := be.Caps[aipapi.CapabilityAutomaticCacheControl]; !ok {
			t.Fatalf("base %q: native official adapter must advertise automatic cache control", baseURL)
		}
		want := aipapi.AutomaticCacheControlRequirement()
		if !slices.Contains(be.DialectSupport.ExtensionTypes, want) {
			t.Fatalf("base %q: dialect support = %+v, want %+v", baseURL, be.DialectSupport.ExtensionTypes, want)
		}
	}
}

func TestNew_nonOfficialOriginsDoNotAdvertiseAutomaticCacheControl(t *testing.T) {
	t.Parallel()
	for _, cfg := range []anthropic.Config{
		{BaseURL: "http://127.0.0.1:1", APIKey: "k"},
		{BaseURL: anthropic.DefaultBaseURL + "/v1", APIKey: "k"},
		{BaseURL: anthropic.DefaultBaseURL + ".evil.test", APIKey: "k"},
		{BaseURL: anthropic.DefaultBaseURL, APIKey: "k", CompatibleModeAuth: true},
	} {
		be := anthropic.New(cfg)
		if _, ok := be.Caps[aipapi.CapabilityAutomaticCacheControl]; ok {
			t.Fatalf("config %+v: non-official adapter must not advertise automatic cache control", cfg)
		}
		for _, cacheControl := range []aipapi.ExtensionRequirement{
			aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement(),
		} {
			if slices.Contains(be.DialectSupport.ExtensionTypes, cacheControl) {
				t.Fatalf("config %+v: dialect support unexpectedly includes %+v", cfg, cacheControl)
			}
		}
	}
}
