package frontendpipe

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

// TestCanonicalCaptureReusesStagingBufferForSpillBlocks pins the allocation
// shape of the large-request path: successive spill blocks must reuse one
// block-sized staging buffer instead of rebuilding the tail from zero. The
// rebuilt tail allocated roughly twice the body size before decode started.
// At handoff the reservation must still cover only the live tail.
//
//nolint:paralleltest // runtime.MemStats TotalAlloc is process-wide; parallel tests would pollute the bound
func TestCanonicalCaptureReusesStagingBufferForSpillBlocks(t *testing.T) {
	for _, tc := range []struct {
		name               string
		blocks, wantBlocks int
		tailLen, wantTail  int
		budget             int64
		chunked            bool
	}{
		{name: "many blocks", blocks: 8, wantBlocks: 8, tailLen: 1000, wantTail: 1000, budget: 32 * spill.Threshold},
		{name: "known tail outgrows staging buffer", blocks: 4, wantBlocks: 4, tailLen: 63 << 10, wantTail: 63 << 10, budget: spill.Threshold},
		{name: "chunked tail spills as a continuation", blocks: 4, wantBlocks: 5, tailLen: 63 << 10, budget: 2 * spill.Threshold, chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head, tail := `{"input":"`, `"}`
			body := make([]byte, tc.blocks*spill.Threshold+tc.tailLen)
			filler := bytes.Repeat([]byte("x"), len(body)-len(head)-len(tail))
			body = append(append([]byte(head), filler...), tail...)

			ledger := spill.NewLedger()
			// Warm the slab pool: the first request in a process allocates its
			// backing, later requests reuse cleared slabs. This test pins the
			// steady-state staging shape, so the one-time backing stays outside
			// the measurement window.
			warm := spill.NewSession(ledger, nil)
			if _, err := warm.Store(bytes.NewReader(make([]byte, len(body)+2*spill.SlabSize)), int64(len(body)+2*spill.SlabSize)); err != nil {
				t.Fatalf("warm spill: %v", err)
			}
			warm.Close()
			session := spill.NewSession(ledger, nil)
			t.Cleanup(session.Close)
			limiter := decodeqos.New(1, tc.budget)
			retained := &retainedBody{limiter: limiter}
			t.Cleanup(retained.close)

			ctx := WithCanonicalSpillLedger(t.Context(), ledger)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/create", bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			if tc.chunked {
				req.ContentLength = -1
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			captured, err := captureCanonical(ctx, httptest.NewRecorder(), req, int64(len(body)), session, nil, retained)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("capture: %v", err)
			}
			if captured.inlineFallback || len(captured.blocks) != tc.wantBlocks || captured.size != int64(len(body)) {
				t.Fatalf("blocks=%d size=%d inline=%t, want %d blocks and %d bytes spilled", len(captured.blocks), captured.size, captured.inlineFallback, tc.wantBlocks, len(body))
			}
			if len(captured.tail) != tc.wantTail {
				t.Fatalf("tail=%d, want %d", len(captured.tail), tc.wantTail)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(len(body)) {
				t.Fatalf("capture allocated %d bytes for a %d-byte body: spill blocks re-grew their staging buffer", allocated, len(body))
			}
			got, err := io.ReadAll(captured.section(ctx, 0, captured.size))
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("captured bytes mismatch: len=%d err=%v", len(got), err)
			}
			// The reused buffer must contribute only its live tail to the retained-byte
			// charge, so an exact replay reservation sees the same admission headroom
			// as a freshly grown short tail. A tail spilled as a continuation must
			// release the staging charge entirely.
			if tc.wantTail > 0 {
				if release, ok, err := limiter.TryRetain(ctx, tc.budget-int64(tc.wantTail)+1); ok || err != nil {
					if ok {
						release()
					}
					t.Fatalf("live tail uncharged at handoff: over-budget reservation succeeded (ok=%t err=%v)", ok, err)
				}
			}
			if release, ok, err := limiter.TryRetain(ctx, tc.budget-int64(tc.wantTail)); err != nil || !ok {
				if ok {
					release()
				}
				t.Fatalf("staging buffer overcharged at handoff: full tail headroom unavailable (ok=%t err=%v)", ok, err)
			} else {
				release()
			}
		})
	}
}
