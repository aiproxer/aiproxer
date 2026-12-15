package streamjson

import (
	"strings"
	"testing"
)

// Regression (PR #3020 review Finding 1): normal "__aip_" slot markers
// are matched by the single-pass markerAt scan in replacements(), never
// by the per-slot escaped-marker search, so Project must not pay a
// jsoncodec.Marshal to precompute escapedMarker for them. Only custom
// (blank whitespace-pattern) markers need the escaped spelling.
func TestProjectNormalSlotEscapedMarkerNotComputed(t *testing.T) {
	t.Parallel()
	call, _ := orderedTextCall(strings.Repeat("x", 4096))
	_, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if !fragments.Present() {
		t.Fatal("expected a projected slot for inline text above threshold")
	}
	for i, slot := range fragments.slots {
		if strings.HasPrefix(slot.marker, "__aip_") && slot.escapedMarker != nil {
			t.Fatalf("slot %d: normal __aip_ marker %q must not precompute escapedMarker (dead Marshal per slot)", i, slot.marker)
		}
	}
}

// Blank (whitespace-only) slots use a whitespace-pattern marker that
// replacements() DOES look up by its JSON-escaped spelling, so the
// precomputed escapedMarker must be present for them.
func TestProjectBlankSlotEscapedMarkerComputed(t *testing.T) {
	t.Parallel()
	call, _ := orderedTextCall(strings.Repeat(" \t", 4096))
	_, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if !fragments.Present() {
		t.Fatal("expected a projected slot for whitespace-only inline text")
	}
	found := false
	for i, slot := range fragments.slots {
		if strings.HasPrefix(slot.marker, "__aip_") {
			continue
		}
		found = true
		if len(slot.escapedMarker) == 0 {
			t.Fatalf("slot %d: custom blank marker %q must precompute escapedMarker", i, slot.marker)
		}
	}
	if !found {
		t.Fatal("expected at least one custom (blank) marker slot")
	}
}

// Characterization guard for removing Measure()'s clone+backfill:
// literal/test-built slots carry no escapedMarker, Measure() must not
// mutate the caller's slots, and Prepare must still encode correctly
// via replacements()' fallback computation.
func TestMeasureDoesNotMutateCallerSlotsAndPrepareStillEncodes(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("a\"b\\c\n", 100)
	fragments := Fragments{slots: []fragment{inlineSlot("slot", text, false)}}
	body, err := fragments.Measure().Prepare(t.Context(), []byte(`{"t":"slot"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if fragments.slots[0].escapedMarker != nil {
		t.Fatal("Measure() mutated the caller's slot escapedMarker")
	}
	res, err := runFragmentsMiddleware(t.Context(), t, Fragments{slots: []fragment{inlineSlot("slot", text, false)}}, `{"t":"slot"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"` + string(marshalStringTB(t, text, false)[1:len(marshalStringTB(t, text, false))-1]) + `"}`
	if string(res.sent) != want {
		t.Fatalf("sent %q, want %q", res.sent, want)
	}
}
