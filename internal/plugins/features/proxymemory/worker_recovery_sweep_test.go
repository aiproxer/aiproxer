package proxymemory

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerInvalidResultSettlementPanicDoesNotStarveAnotherBank(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase2Batch = 1
	cfg.PollInterval = time.Minute
	cfg.Lease = 30 * time.Second
	alice := workerBankOfOwner(workerOwnerFor("alice", workerTestProject))
	bob := workerBankOfOwner(workerOwnerFor("bob", workerTestProject))
	alice.ErasureEpoch, bob.ErasureEpoch = 1, 1
	h := workerPhase2PoolHarness(t, cfg, alice, bob)
	h.store.bankPool[0].LeaseUntilMS = h.base.Add(cfg.Lease).UnixMilli()
	h.store.bankPool[1].LeaseUntilMS = h.base.Add(3 * cfg.PollInterval).UnixMilli()
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	h.store.panicMethod = "record-phase-failure"
	h.aux.text = workerInvalidOutput
	h.aux.receipt = linkedWorkerReceipt(h.base)

	for range 2 {
		h.worker.Tick(t.Context())
		h.clock.Advance(cfg.PollInterval)
	}
	require.Equal(t, float64(2), captureCounter(t, h.metrics, EventWorkerPanic))
	require.Empty(t, h.store.bankFailCalls(), "no standalone failure write after uncertain settlement")
	h.aux.text = workerPhase2Output

	h.worker.Tick(t.Context())
	calls := h.store.publishCalls()
	require.Len(t, calls, 1)
	require.Equal(t, bob.Owner, calls[0].bank.Owner, "the sweep must advance past Alice even after repeated settlement panics")
	workerAssertNoPanicLeak(t, h)
}

type crossedStorePanic struct{}

func (crossedStorePanic) Error() string   { return "driver recovered a panic" }
func (crossedStorePanic) RecoveredPanic() {}

func TestWorkerShortBankRetryDoesNotStarveAnotherOwner(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("store_recovered=%t", recovered), func(t *testing.T) {
			cfg := workerTestConfig()
			cfg.Phase2Batch = 1
			cfg.PollInterval = time.Minute
			cfg.RetryBackoff = time.Second
			h := newWorkerTestHarness(t, cfg)
			h.aux.text = workerPhase2Output
			poisoned := workerOwnerFor("alice", workerTestProject)
			healthy := workerOwnerFor("bob", workerTestProject)
			h.store.bankPool = []ClaimedBank{workerBankOfOwner(poisoned), workerBankOfOwner(healthy)}
			h.store.extractions = []Extraction{workerExtraction(h.base)}
			failures := 0
			h.store.publishErrFor = func(bank ClaimedBank) error {
				if bank.Owner == healthy {
					h.store.bankPool = h.store.bankPool[:1]
					return nil
				}
				failures++
				if recovered {
					return fmt.Errorf("publish: %w", crossedStorePanic{})
				}
				panic(workerPanicSecret)
			}

			for range 3 {
				h.worker.Tick(t.Context())
				h.clock.Advance(cfg.PollInterval)
			}
			require.Equal(t, float64(1), captureCounter(t, h.metrics, EventPhase2Published),
				"the healthy bank must publish while the leading bank still fails")
			require.Positive(t, failures)
			require.Equal(t, float64(failures), captureCounter(t, h.metrics, EventWorkerPanic))
			prior := failures
			for range 3 {
				h.worker.Tick(t.Context())
				h.clock.Advance(cfg.PollInterval)
			}
			require.Greater(t, failures, prior, "a sweep must not permanently quarantine a failing bank")
			workerAssertNoPanicLeak(t, h)
		})
	}
}
