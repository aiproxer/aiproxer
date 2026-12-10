package compactionfacts

import (
	"strings"
	"testing"
)

func TestTextMatcherMarkersUseSingleSearch(t *testing.T) {
	t.Parallel()
	tm := NewTextMatcher()
	if got := tm.markerSearches([]byte("ordinary history without any signature")); got != 1 {
		t.Fatalf("marker presence must be one search pass, performed %d", got)
	}
	tm.FeedChunk("context checkpoint compaction")
	if got := tm.markerSearches([]byte("more ordinary history")); got != 1 {
		t.Fatalf("later chunk must still be one search pass, performed %d", got)
	}
	for _, marker := range knownStartMarkers[1:] {
		tm.found[marker] = true
	}
	if got := tm.markerSearches([]byte(knownStartMarkers[0])); !tm.found[knownStartMarkers[0]] || got > 1 {
		t.Fatalf("remaining marker not matched: %d", got)
	}
	if got := tm.markerSearches([]byte("all markers already found")); got != 0 {
		t.Fatalf("completed marker set must skip searching, performed %d", got)
	}
}

func TestTextMatcherMarkersMatchPerPatternSearch(t *testing.T) {
	t.Parallel()
	fields := []string{
		"",
		"ordinary history",
		"CONTEXT CHECKPOINT COMPACTION",
		"Context Summary: and <Summary>",
		"[context compaction \u2014 reference only]",
		"pre\u017Ferve chec\u212Apoint",
		"resum\u00E9 \U0001F600 context",
		"# USER\n# Assistant\nobjective important details work state next move relevant files",
		"the following is the conversation history:",
		"state snapshot generate verify condense session summary preserve",
		string([]byte{'c', 'o', 'n', 't', 'e', 'x', 't', 0xFF, 'c', 'h', 'e', 'c', 'k', 'p', 'o', 'i', 'n', 't'}),
	}
	for _, field := range fields {
		for split := range len(field) + 1 {
			tm := NewTextMatcher()
			tm.feed([]byte(field[:split]), "", false)
			tm.feed([]byte(field[split:]), "", false)
			tm.EndField()
			want := strings.ToLower(field)
			for _, marker := range knownStartMarkers {
				if got, expected := tm.found[marker], strings.Contains(want, marker); got != expected {
					t.Fatalf("field %q split %d marker %q: got %v want %v", field, split, marker, got, expected)
				}
			}
		}
	}
}

func TestTextMatcherMarkersMatchFieldsIndependently(t *testing.T) {
	t.Parallel()
	tm := NewTextMatcher()
	tm.FeedField(strings.Repeat("\u00E9", 100) + "Context Checkpoint")
	tm.FeedField("Compaction " + strings.Repeat("z", 100))
	if tm.found[MarkerCodexCheckpoint] {
		t.Fatal("field boundary must prevent a marker spanning two fields")
	}
}
