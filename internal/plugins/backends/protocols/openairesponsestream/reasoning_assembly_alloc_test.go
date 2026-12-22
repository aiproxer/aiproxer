//go:build !race

package openairesponsestream

import (
	"strings"
	"testing"
)

//nolint:paralleltest // allocation budget is sensitive to cross-test scheduling vs pool state
func TestMapper_ReasoningDeltaAccumulationAllocBudget(t *testing.T) {
	// Claim: appending many small reasoning summary/content deltas to a
	// draft costs amortized O(1) allocations per chunk (builder growth),
	// not one fresh string per chunk. Mutant: p.text += delta allocates
	// once per delta (~2n extra allocs here) and copies the accumulated
	// prefix each time, quadratic heap traffic within the 8 MiB
	// assembly bound.
	const n = 200
	chunk := strings.Repeat("s", 64)
	var err error
	allocs := testing.AllocsPerRun(5, func() {
		m, _ := newTestMapper()
		for i := 0; i < n; i++ {
			if err = m.ReasoningSummaryTextDelta("rs_alloc", 0, 0, chunk); err != nil {
				return
			}
			if err = m.ReasoningTextDelta("rs_alloc", 0, 0, chunk); err != nil {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// Calibrated on this machine: builder growth allocates O(log total)
	// per part; the += mutant measured ~2n extra allocs/run. Cap sits
	// between the two.
	const maxAllocs = 60
	if int(allocs) > maxAllocs {
		t.Fatalf("allocs per run=%g (n=%d deltas x2 parts), want <= %d", allocs, n, maxAllocs)
	}
}
