package compactionfacts

import (
	"bytes"
	"math/rand"
	"testing"
)

func TestPackedTransitionsMatchSubstringSearch(t *testing.T) {
	patterns := [][]byte{[]byte("abc"), []byte("bc"), []byte("c"), []byte("abca"), {0, 255}, {255}, {128, 0}}
	a := newMarkerAutomaton(patterns)
	rng := rand.New(rand.NewSource(71))
	for range 1000 {
		buf := make([]byte, 256)
		_, _ = rng.Read(buf)
		for _, p := range patterns {
			if rng.Intn(2) == 0 {
				copy(buf[rng.Intn(len(buf)-len(p)+1):], p)
			}
		}
		var state uint32
		var got, want uint64
		for _, c := range buf {
			state = a.next[uint16(state)][c]
			if state&markerMatchFlag != 0 {
				got |= a.out[uint16(state)]
			} else if a.out[uint16(state)] != 0 {
				t.Fatal("missing output flag")
			}
		}
		for i, p := range patterns {
			if bytes.Contains(buf, p) {
				want |= 1 << uint(i)
			}
		}
		if got != want {
			t.Fatalf("marker mask=%b want %b", got, want)
		}
	}
}

func TestPackedKnownMarkersMatchFoldedCorpus(t *testing.T) {
	rng := rand.New(rand.NewSource(131))
	for range 500 {
		buf := make([]byte, 1024)
		_, _ = rng.Read(buf)
		m := NewTextMatcher()
		for i, p := range knownStartMarkersBytes {
			if rng.Intn(4) == 0 {
				copy(buf[rng.Intn(len(buf)-len(p)+1):], p)
			}
			if i < rng.Intn(len(knownStartMarkers)) {
				m.found[knownStartMarkers[i]] = true
			}
		}
		want := make(map[string]bool)
		for i, p := range knownStartMarkersBytes {
			marker := knownStartMarkers[i]
			want[marker] = m.found[marker] || bytes.Contains(buf, p)
		}
		m.markerSearches(buf)
		for marker, found := range want {
			if m.found[marker] != found {
				t.Fatalf("marker %q got %v want %v", marker, m.found[marker], found)
			}
		}
	}
}
