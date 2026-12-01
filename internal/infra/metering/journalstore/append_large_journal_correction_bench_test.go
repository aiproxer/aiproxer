package journalstore

import (
	"context"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// BenchmarkMemoryAppendCorrectionAtLargeJournal extends the correction family
// to a journal size a long-running process actually reaches. A correction used
// to rescan and rebuild the whole supersession graph before validating, so its
// cost was proportional to the stored history; this benchmark makes that shape
// visible against 4096 and 16384 stored facts.
func BenchmarkMemoryAppendCorrectionAtLargeJournal(b *testing.B) {
	for _, size := range []int{4096, 16384} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			store := seededAtRestJournal(b, size)
			ctx := context.Background()
			b.ReportAllocs()
			i := 0
			// Repeat the same range of journal sizes under time-based runs.
			const batchSize = 300
			for b.Loop() {
				if i == batchSize {
					b.StopTimer()
					store = seededAtRestJournal(b, size)
					i = 0
					b.StartTimer()
				}
				corr := benchAtRestFact(size + i)
				corr.FactID = fmt.Sprintf("corr-large-%d", i)
				corr.Sequence = int64(size+i)*2 + 1
				corr.Kind = metering.FactKindCorrection
				corr.Supersedes = []string{"fact-0"}
				if err := store.Append(ctx, corr); err != nil {
					b.Fatalf("append correction: %v", err)
				}
				i++
			}
		})
	}
}
