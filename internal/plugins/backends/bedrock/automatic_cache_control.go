package bedrock

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	bedrockdoc "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
)

// automaticCacheModelFamilies are the Claude families AWS documents for
// Converse automatic caching (top-level cache_control through
// additionalModelRequestFields). A model ID may carry a region or inference
// profile prefix and a version suffix, so match the family stem.
var automaticCacheModelFamilies = []string{
	"anthropic.claude-haiku-4-5",
	"anthropic.claude-sonnet-4-6",
	"anthropic.claude-opus-4-7",
	"anthropic.claude-opus-4-8",
	"anthropic.claude-opus-5",
	"anthropic.claude-sonnet-5",
	"anthropic.claude-haiku-5-5",
}

// automaticCacheRepresentable reports whether this exact destination can carry
// a client automatic directive. AWS documents automatic caching per model
// family but only the default five-minute lifetime for the top-level field, so
// an explicit one-hour request is not represented here and falls back to the
// ordinary reported degradation.
func automaticCacheRepresentable(modelID string, ttl aipapi.AutomaticCacheTTL) bool {
	if ttl == aipapi.AutomaticCacheTTL1h {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(modelID))
	for _, family := range automaticCacheModelFamilies {
		if strings.Contains(low, family) {
			return true
		}
	}
	return false
}

// automaticCacheSupported reports whether this exact destination and request
// can carry a client automatic directive.
func automaticCacheSupported(call aipapi.Call, modelID string) bool {
	ttl, present, err := call.AutomaticCacheControl()
	return err == nil && present && automaticCacheRepresentable(modelID, ttl)
}

// applyClientAutomaticCache maps the canonical automatic directive onto
// Converse's additionalModelRequestFields. Omitted TTL, explicit 5m and the
// AWS default all serialize as the ephemeral marker alone.
func applyClientAutomaticCache(in *bedrockruntime.ConverseStreamInput, call aipapi.Call) bool {
	ttl, present, err := call.AutomaticCacheControl()
	if err != nil || !present || ttl == aipapi.AutomaticCacheTTL1h {
		return false
	}
	in.AdditionalModelRequestFields = bedrockdoc.NewLazyDocument(map[string]any{
		"cache_control": map[string]any{"type": "ephemeral"},
	})
	return true
}
