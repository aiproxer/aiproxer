package runtimebundle_test

import (
	"net/http"
	"net/netip"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestAdminIPBlocks_SurviveGenerationRecompileWhileAdaptiveDisabled(t *testing.T) {
	cfg := sdReloadConfig(t, func(c *config.Config) { c.Access.SelfDefense.Enabled = new(false); selfDefenseResolverConfig(c) })
	ps := sdReloadHost(t, cfg)
	first := sdReloadCompile(t, ps, cfg, nil)
	p := netip.MustParsePrefix("2001:db8::/64")
	if _, err := ps.IPBlocks.Put(p, 0, ""); err != nil {
		t.Fatal(err)
	}
	second := sdReloadCompile(t, ps, cfg, nil)
	for _, g := range []sdReloadGeneration{first, second} {
		if g.policy != nil {
			t.Fatal("adaptive policy enabled")
		}
		rec := sdReloadServe(t, g.plane.Handler(), "/v1/models", "2001:db8::1")
		if rec.Code != http.StatusForbidden || rec.Body.String() != "Forbidden\n" {
			t.Fatalf("block not applied: %d %q", rec.Code, rec.Body.String())
		}
	}
}
