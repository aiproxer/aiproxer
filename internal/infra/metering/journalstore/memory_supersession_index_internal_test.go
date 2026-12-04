package journalstore

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// TestMemoryStore_SupersessionIndexMatchesFullRebuild pins the insert-maintained
// supersession indexes to the journal-wide rebuild they replaced: the edge
// graph and the trimmed FactID target lookup must agree with a full scan of the
// stored rows, including rows seeded by SeedSourceKeyForTest.
func TestMemoryStore_SupersessionIndexMatchesFullRebuild(t *testing.T) {
	t.Parallel()
	s, err := NewMemoryStore(MemoryConfig{StoreID: "mem-index-parity"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Legacy-shaped rows: seeded under explicit source keys, one with a
	// whitespace-padded FactID so the trimmed index is exercised.
	if err := s.SeedSourceKeyForTest("seed-base", indexedFact("  base-delta  ", "stream-parity", 1)); err != nil {
		t.Fatalf("seed base delta: %v", err)
	}
	replacement := indexedFact("seed-replacement", "stream-parity", 2)
	replacement.Kind = metering.FactKindAuthoritativeReplacement
	replacement.Supersedes = []string{" base-delta "}
	if err := s.SeedSourceKeyForTest("seed-replacement", replacement); err != nil {
		t.Fatalf("seed replacement: %v", err)
	}

	correction := indexedFact("correction", "stream-parity", 3)
	correction.Kind = metering.FactKindCorrection
	correction.Supersedes = []string{"seed-replacement"}
	if err := s.Append(ctx, correction); err != nil {
		t.Fatalf("append correction: %v", err)
	}
	if err := s.Append(ctx, indexedFact("plain-delta", "stream-parity", 4)); err != nil {
		t.Fatalf("append plain delta: %v", err)
	}
	// A duplicate trimmed FactID in another stream is a distinct identity, so it
	// is accepted; the target lookup must keep the earliest row as its answer,
	// exactly as the former whole-journal scan did.
	if err := s.Append(ctx, indexedFact(" correction ", "stream-other", 5)); err != nil {
		t.Fatalf("append duplicate trimmed fact id: %v", err)
	}

	for round := range 2 {
		suffix := strconv.Itoa(round)
		wantEdges := supersessionEdgesFromFacts(s.facts)
		if len(wantEdges) != len(s.supersessionEdges) {
			t.Fatalf("round %d: edges %v want %v", round, s.supersessionEdges, wantEdges)
		}
		for from, want := range wantEdges {
			got := s.supersessionEdges[from]
			if len(got) != len(want) {
				t.Fatalf("round %d: edges[%q] = %v want %v", round, from, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("round %d: edges[%q][%d] = %q want %q", round, from, i, got[i], want[i])
				}
			}
		}

		wantByFactID := make(map[string]int, len(s.facts))
		for i, row := range s.facts {
			id := strings.TrimSpace(row.fact.FactID)
			if _, ok := wantByFactID[id]; !ok {
				wantByFactID[id] = i
			}
		}
		if len(wantByFactID) != len(s.byFactID) {
			t.Fatalf("round %d: byFactID %v want %v", round, s.byFactID, wantByFactID)
		}
		for id, wantIdx := range wantByFactID {
			if gotIdx, ok := s.byFactID[id]; !ok || gotIdx != wantIdx {
				t.Fatalf("round %d: byFactID[%q] = (%d, %t), want (%d, true)", round, id, gotIdx, ok, wantIdx)
			}
		}

		// A correction still resolves targets through the index: a target in
		// another stream is refused, because the earliest row for the shared
		// FactID is the one the index answers with.
		crossStream := indexedFact("cross-stream-"+suffix, "stream-other", 6+int64(round)*2)
		crossStream.Kind = metering.FactKindCorrection
		crossStream.Supersedes = []string{"plain-delta"}
		if err := s.Append(ctx, crossStream); !errors.Is(err, ErrSupersessionTarget) {
			t.Fatalf("round %d: cross-stream correction got %v want ErrSupersessionTarget", round, err)
		}
		earliest := indexedFact("earliest-target-"+suffix, "stream-parity", 7+int64(round)*3)
		earliest.Kind = metering.FactKindCorrection
		earliest.Supersedes = []string{"correction"}
		if err := s.Append(ctx, earliest); err != nil {
			t.Fatalf("round %d: correction of trimmed identity: %v", round, err)
		}
	}
}

// indexedFact builds a valid non-superseding fact for index-parity coverage.
func indexedFact(factID, streamID string, seq int64) metering.Fact {
	fact := benchAtRestFact(0)
	fact.FactID = factID
	fact.StreamID = streamID
	fact.Sequence = seq
	fact.Supersedes = nil
	return fact
}
