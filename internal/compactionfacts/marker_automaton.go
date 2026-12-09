package compactionfacts

import (
	"bytes"
	"math/bits"
)

var startMarkerAutomaton *markerAutomaton

const (
	markerAutomatonNoEdge = ^uint32(0)
	markerMatchFlag       = uint32(1 << 16)
)

// Each completed transition packs a 16-bit destination and a match-present
// flag, so the ordinary byte path needs one indexed load and no output lookup.
// The table is built once from the fixed start markers, never request data.
type markerAutomaton struct {
	next [][256]uint32
	out  []uint64
}

func newMarkerAutomaton(patterns [][]byte) *markerAutomaton {
	if len(patterns) > 64 {
		panic("compactionfacts: marker automaton output mask is too small")
	}
	a := &markerAutomaton{}
	a.addNode()
	for id, p := range patterns {
		if len(p) == 0 {
			panic("compactionfacts: empty marker pattern")
		}
		state := uint32(0)
		for _, c := range p {
			next := a.next[state][c]
			if next == markerAutomatonNoEdge {
				next = a.addNode()
				a.next[state][c] = next
			}
			state = next
		}
		a.out[state] |= 1 << uint(id)
	}
	a.linkFailures()
	for i := range a.next {
		for c, next := range a.next[i] {
			if a.out[next] != 0 {
				a.next[i][c] = next | markerMatchFlag
			}
		}
	}
	return a
}

func (a *markerAutomaton) addNode() uint32 {
	if len(a.next) >= int(markerMatchFlag) {
		panic("compactionfacts: marker automaton exceeds node limit")
	}
	id := uint32(len(a.next))
	var row [256]uint32
	for i := range row {
		row[i] = markerAutomatonNoEdge
	}
	a.next = append(a.next, row)
	a.out = append(a.out, 0)
	return id
}

func (a *markerAutomaton) linkFailures() {
	fail := make([]uint32, len(a.next))
	queue := make([]uint32, 0, len(a.next))
	for c, next := range a.next[0] {
		if next == markerAutomatonNoEdge {
			a.next[0][c] = 0
			continue
		}
		queue = append(queue, next)
	}
	for head := 0; head < len(queue); head++ {
		state := queue[head]
		a.out[state] |= a.out[fail[state]]
		for c, next := range a.next[state] {
			if next != markerAutomatonNoEdge {
				fail[next] = a.next[fail[state]][c]
				queue = append(queue, next)
			} else {
				a.next[state][c] = a.next[fail[state]][c]
			}
		}
	}
}

func (tm *TextMatcher) markerSearches(folded []byte) int {
	remaining := len(knownStartMarkers) - len(tm.found)
	if remaining <= 0 {
		return 0
	}
	// The standard-library substring search wins when few patterns remain.
	if remaining <= 7 {
		for i, p := range knownStartMarkersBytes {
			marker := knownStartMarkers[i]
			if !tm.found[marker] && bytes.Contains(folded, p) {
				tm.found[marker] = true
			}
		}
		return remaining
	}
	a := startMarkerAutomaton
	state := uint32(0)
	for _, c := range folded {
		state = a.next[uint16(state)][c]
		if state < markerMatchFlag {
			continue
		}
		mask := a.out[uint16(state)]
		for mask != 0 {
			name := knownStartMarkers[bits.TrailingZeros64(mask)]
			if !tm.found[name] {
				tm.found[name] = true
			}
			mask &= mask - 1
		}
	}
	return 1
}
