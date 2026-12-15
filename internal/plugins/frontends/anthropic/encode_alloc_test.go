//go:build !race

package anthropic

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

//nolint:paralleltest // allocation budget is sensitive to cross-test scheduling vs httptest/pool state
func TestWriteStreamSSE_AllocBudget_textOnly(t *testing.T) {
	const n = 200
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{MessageID: "msg_alloc"}
	allocs := testing.AllocsPerRun(5, func() {
		rec := httptest.NewRecorder()
		es := &benchAnthropicTokenStream{n: n}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			t.Fatal(err)
		}
	})
	// Baseline 36 allocs/run for n=200 with grouped delta scratch (one heap
	// object per stream; see BenchmarkWriteStreamSSE_textDeltas -benchmem).
	// Cap is baseline+1: ungrouping the scratch into three escapes costs 38,
	// and a per-event escape adds +n; both must fail.
	//
	// Excluded under -race (build tag above): sync.Pool drops entries on Put
	// with probability 1/4 in race builds, so the pooled SSE encoder misses
	// ~51 of 205 flushes per run at ~5 allocs each and inflates the count
	// to ~290 regardless of the code under test.
	const maxAllocs = 37
	if int(allocs) > maxAllocs {
		t.Fatalf("allocs per run=%g (n=%d deltas), want <= %d", allocs, n, maxAllocs)
	}
}
