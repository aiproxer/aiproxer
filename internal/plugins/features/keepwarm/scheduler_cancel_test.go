package keepwarm

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// claimDue stores a per-claim WithCancel in target.cancel; completion must
// invoke it, or one cancel registration accumulates in the generation
// parent context per completed renewal.
func TestManagerApplyCancelsClaimContext(t *testing.T) {
	t.Parallel()
	canceled := false
	target := &targetState{
		revision: 1,
		backend:  "be1",
		inFlight: true,
		cancel:   func() { canceled = true },
		observation: promptcache.Observation{
			Handle: promptcache.Handle("handle-1"),
		},
	}
	epoch := &idleEpoch{
		aLegID:   "aleg-1",
		revision: 1,
		targets:  map[string]*targetState{"k1": target},
	}
	m := &Manager{
		cfg:     Config{},
		epochs:  map[string]*idleEpoch{"aleg-1": epoch},
		metrics: map[string]uint64{},
	}
	job := &renewJob{
		aLeg: "aleg-1", epoch: 1, key: "k1", targetRev: 1,
		target: target, handle: promptcache.Handle("handle-1"),
	}
	record := &RenewalRecord{}
	m.apply(job, promptcache.RenewResponse{
		Result: promptcache.RenewResult{Status: promptcache.Renewed},
	}, nil, record)

	if !canceled {
		t.Fatal("apply did not cancel the per-claim context")
	}
	if target.cancel != nil {
		t.Fatal("target.cancel must be cleared after completion")
	}
	if record.Stale {
		t.Fatal("completion must not be reported stale")
	}
}
