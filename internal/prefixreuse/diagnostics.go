package prefixreuse

import (
	"context"
)

// Decision is a closed, content-free vocabulary. Decode decisions account for
// every enabled HTTP decode opportunity, not just successful resumed turns.
type Decision uint8

const (
	LookupHit Decision = iota
	LookupMiss
	BudgetDenied
	Evicted
	Expired
	Retired
	Stale
	VerifiedResume
	DecodeColdStart
	DecodeResumed
	DecodeMismatch
	DecodeUnsupported
	DecodeError
	DecodeLookupMiss
	DecodeUnverifiable
	DecodeAuthority
	DecodeUnavailable
	DecodeBudget
	CandidateDiscarded
	Published
	StoreUnsupported
	StoreStartRefused
	DecisionLimit
)

func (d Decision) String() string {
	names := [...]string{
		"lookup_hit", "lookup_miss", "budget", "evicted", "expired", "retired", "stale", "verified_resume",
		"decode_cold_start", "decode_resumed", "decode_mismatch", "decode_unsupported", "decode_error",
		"decode_lookup_miss", "decode_unverifiable", "decode_authority", "decode_unavailable",
		"decode_budget", "candidate_discarded", "published", "store_unsupported", "store_start_refused",
	}
	if d >= DecisionLimit {
		return "unknown"
	}
	return names[d]
}

func (b *Budget) RecordDecision(d Decision) {
	if d < DecisionLimit {
		b.decisions[d].Add(1)
	}
}

func (b *Budget) DecisionCount(d Decision) uint64 {
	if d >= DecisionLimit {
		return 0
	}
	return b.decisions[d].Load()
}

func (s *Store) RecordDecision(d Decision) { s.budget.RecordDecision(d) }

func (s *Store) probeScope(ctx context.Context, in ProbeInput, probe ScopeProbe) (ScopeProof, bool) {
	if s.cfg.ObserveProbe == nil {
		return probe(ctx, in)
	}
	start := s.cfg.Now()
	proof, ok := probe(ctx, in)
	duration := s.cfg.Now().Sub(start)
	if duration < 0 {
		duration = 0
	}
	s.cfg.ObserveProbe(duration)
	return proof, ok
}
