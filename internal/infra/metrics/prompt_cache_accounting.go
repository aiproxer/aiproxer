package metrics

import (
	"math"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

// normalizedPromptTokens counts ordinary input and each cache subset once.
// It does not use output-inclusive totals or infer absent exclusive counters.
func normalizedPromptTokens(ev usage.Event) (int, bool) {
	p := ev.Presence
	if ev.Plane != aipapi.UsagePlaneProviderBillable || ev.Source != aipapi.UsageSourceProviderReported ||
		ev.Authority != aipapi.UsageAuthorityAuthoritative || !p.InputTokens || ev.InputTokens < 0 {
		return 0, false
	}
	total, remaining := ev.InputTokens, ev.InputTokens
	for _, component := range [...]struct {
		tokens   int
		present  bool
		excluded bool
	}{
		{ev.CacheReadTokens, p.CacheReadTokens, ev.InputTokensExcludeCacheRead},
		{ev.CacheWriteTokens, p.CacheWriteTokens, ev.InputTokensExcludeCacheWrite},
	} {
		if !component.present {
			if component.excluded || component.tokens != 0 {
				return 0, false
			}
			continue
		}
		if component.tokens < 0 {
			return 0, false
		}
		if component.excluded {
			if component.tokens > math.MaxInt-total {
				return 0, false
			}
			total += component.tokens
		} else {
			if component.tokens > remaining {
				return 0, false
			}
			remaining -= component.tokens
		}
	}
	return total, total > 0
}
