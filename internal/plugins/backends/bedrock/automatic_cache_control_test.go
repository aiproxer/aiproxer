package bedrock

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func automaticCacheTestCall(t *testing.T, ttl aipapi.AutomaticCacheTTL) aipapi.Call {
	t.Helper()
	ext, err := aipapi.NewAutomaticCacheControl(ttl)
	if err != nil {
		t.Fatal(err)
	}
	return aipapi.Call{
		Items:              []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
}

func TestAutomaticCacheRepresentable_ExactDestinations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		model   string
		ttl     aipapi.AutomaticCacheTTL
		enabled bool
	}{
		{name: "documented family", model: "us.anthropic.claude-sonnet-4-6", ttl: aipapi.AutomaticCacheTTLDefault, enabled: true},
		{name: "explicit 5m", model: "anthropic.claude-haiku-4-5-20251001-v1:0", ttl: aipapi.AutomaticCacheTTL5m, enabled: true},
		{name: "explicit 1h is not the documented marker", model: "us.anthropic.claude-sonnet-4-6", ttl: aipapi.AutomaticCacheTTL1h},
		{name: "unknown model", model: "amazon.nova-pro-v1:0", ttl: aipapi.AutomaticCacheTTLDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := automaticCacheRepresentable(tc.model, tc.ttl); got != tc.enabled {
				t.Fatalf("representable = %v, want %v", got, tc.enabled)
			}
		})
	}
}
