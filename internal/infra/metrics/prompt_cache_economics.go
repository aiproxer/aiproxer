package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

const (
	economicsWindow           = 2 * time.Minute
	economicsHealthyRead      = 0.90
	economicsMinimumRead      = 32000
	economicsMinimumLoss      = 4096
	economicsMinimumLossFrac  = 0.03
	economicsMinimumWrite     = 8192
	economicsMinimumWriteFrac = 0.25
)

// GenerationObserver binds comparisons to the immutable generation that
// delivered the sample. An overlapping retired generation cannot masquerade
// as the new configuration just because its usage arrived after publication.
func (d *PromptCacheCollapse) GenerationObserver() usage.Observer {
	if d == nil {
		return nil
	}
	if !d.cfg.EconomicsEnabled {
		return d
	}
	return &cacheEconomicsObserver{detector: d}
}

type cacheEconomicsObserver struct{ detector *PromptCacheCollapse }

func (o *cacheEconomicsObserver) OnUsage(ctx context.Context, ev usage.Event) error {
	return o.detector.onUsage(ctx, ev, o)
}

type cacheEconomicsState struct {
	seq        uint64
	generation *cacheEconomicsObserver
	baseline   cacheEconomicsBaseline
}

type cacheEconomicsBaseline struct {
	at             time.Time
	identity       switchIdentityEvidence
	system         [32]byte
	principal      string
	prompt, read   int
	partial, write bool
}

type cacheEconomicsSignals struct {
	eligible       bool
	skip           string
	prior          int
	partial, write bool
}

func (s *cacheCollapseState) observeEconomics(ev usage.Event, prompt int, now time.Time, generation *cacheEconomicsObserver, coldRatio float64) cacheEconomicsSignals {
	signals := cacheEconomicsSignals{eligible: true}
	if ev.PromptCacheLaunchSeq == 0 || !ev.PromptCacheFirstSequentialAttempt {
		signals.skip = "unsequenced_or_alternate_attempt"
		return signals
	}
	if s.economics == nil {
		s.economics = new(cacheEconomicsState)
	}
	state := s.economics
	if ev.PromptCacheLaunchSeq <= state.seq {
		return cacheEconomicsSignals{}
	}
	state.seq = ev.PromptCacheLaunchSeq
	baseline := &state.baseline
	if state.generation != generation {
		*baseline = cacheEconomicsBaseline{}
		state.generation = generation
	}
	identity := switchIdentityEvidenceFromEvent(ev)
	if ev.PrincipalID == "" || identity.core == [32]byte{} ||
		(identity.openCredential == [32]byte{} && identity.providerAccount == [32]byte{}) {
		*baseline = cacheEconomicsBaseline{}
		signals.skip = "cache_domain_unknown"
		return signals
	}
	if ev.StructuralCause != "" {
		*baseline = cacheEconomicsBaseline{}
		signals.skip = "known_structure_change"
		return signals
	}
	if baseline.read != 0 {
		switch {
		case !baseline.identity.equal(identity) || baseline.principal != ev.PrincipalID:
			*baseline = cacheEconomicsBaseline{}
			signals.skip = "cache_domain_changed"
		case baseline.system != ev.SystemPromptDigest || prompt < baseline.prompt:
			*baseline = cacheEconomicsBaseline{}
			signals.skip = "structure_changed_or_prompt_shrank"
		case now.Sub(baseline.at) >= economicsWindow || now.Before(baseline.at):
			*baseline = cacheEconomicsBaseline{}
		}
	}
	read := ev.CacheReadTokens
	ratio := float64(read) / float64(prompt)
	if baseline.read != 0 {
		loss := baseline.read - read
		signals.prior = baseline.read
		// Existing collapse diagnostics own cold streaks, not partial losses.
		if !baseline.partial && ratio > coldRatio && loss >= economicsMinimumLoss &&
			float64(loss) >= economicsMinimumLossFrac*float64(baseline.read) {
			baseline.partial, signals.partial = true, true
		}
		if !baseline.write && ev.Presence.CacheWriteTokens && ev.CacheWriteTokens >= economicsMinimumWrite &&
			float64(ev.CacheWriteTokens) >= economicsMinimumWriteFrac*float64(prompt) {
			baseline.write, signals.write = true, true
		}
	}
	if read >= economicsMinimumRead && ratio >= economicsHealthyRead && read >= baseline.read {
		*baseline = cacheEconomicsBaseline{at: now, identity: identity, system: ev.SystemPromptDigest, principal: ev.PrincipalID, prompt: prompt, read: read}
	}
	return signals
}

func (m *PromptCacheCollapseProm) countEconomics(outcome string) {
	if m != nil {
		m.economics.WithLabelValues(outcome).Inc()
	}
}

func (d *PromptCacheCollapse) reportEconomics(ctx context.Context, ev usage.Event, signals cacheEconomicsSignals) {
	d.prom.countEconomics("eligible_sample")
	if signals.skip != "" {
		d.prom.countEconomics(signals.skip)
	}
	if signals.partial {
		const code = "suspected_partial_cache_regression"
		d.prom.countEconomics(code)
		if d.log != nil {
			d.log.LogAttrs(ctx, slog.LevelWarn, code, slog.Int("prior_cache_read_tokens", signals.prior), slog.Int("cache_read_tokens", ev.CacheReadTokens))
		}
	}
	if signals.write {
		const code = "large_cache_write_event"
		d.prom.countEconomics(code)
		if d.log != nil {
			d.log.LogAttrs(ctx, slog.LevelWarn, code, slog.Int("cache_write_tokens", ev.CacheWriteTokens))
		}
	}
}
