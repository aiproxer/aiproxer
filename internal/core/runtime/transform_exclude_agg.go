package runtime

import (
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

const canonicalUnrepresentableReplay = "unrepresentable_replay"

type transformExcludeTracker struct {
	mu sync.Mutex
	transformExcludeSummary
}

type exclusionKind uint8

const (
	exclusionReplay exclusionKind = 1 << iota
	exclusionGeneric
	exclusionPolicy
	exclusionOther
	exclusionNonPolicyFailure
)

type transformExcludeSummary struct {
	count int
	kinds exclusionKind
}

func (t *transformExcludeTracker) noteTransform(reason string) {
	kind := exclusionGeneric
	if reason == canonicalUnrepresentableReplay {
		kind = exclusionReplay
	}
	t.merge(transformExcludeSummary{count: 1, kinds: kind})
}

func (t *transformExcludeTracker) notePolicy() {
	t.merge(transformExcludeSummary{count: 1, kinds: exclusionPolicy})
}

func (t *transformExcludeTracker) noteOther() {
	t.merge(transformExcludeSummary{kinds: exclusionOther})
}

func (t *transformExcludeTracker) noteNonPolicyFailure() {
	t.merge(transformExcludeSummary{kinds: exclusionNonPolicyFailure})
}

func (t *transformExcludeTracker) snapshot() transformExcludeSummary {
	if t == nil {
		return transformExcludeSummary{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.transformExcludeSummary
}

func (t *transformExcludeTracker) merge(s transformExcludeSummary) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.count += s.count
	t.kinds |= s.kinds
}

func (t *transformExcludeTracker) allExcludedError() error {
	return t.snapshot().allExcludedError()
}

func (t transformExcludeSummary) allExcludedError() error {
	if t.count == 0 || t.kinds&exclusionOther != 0 {
		return nil
	}
	switch t.kinds &^ exclusionNonPolicyFailure {
	case exclusionPolicy:
		if t.kinds&exclusionNonPolicyFailure != 0 {
			return nil
		}
		return aipapi.NewPolicyDeniedError(feature.StageIDCandidateAttemptTransform, "", "candidate_policy_excluded", policydecision.CategoryDenied, "No route candidate is permitted by request policy.", nil)
	case exclusionReplay:
		return aipapi.ErrAllCandidatesUnrepresentableReplay
	default:
		return aipapi.ErrAllCandidatesExcluded
	}
}
