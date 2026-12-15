package streamjson

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var projectBenchSink aipapi.Call

// projectScaleCall builds a 172-item ordered call at the egress scale from
// the #3135 profile: every item carries one inline text part, and the last
// slottable items carry text large enough for Project to slot. Items before
// that carry ordinary short history text that never slots.
func projectScaleCall(tb testing.TB, small, slottable string, slottableCount int) aipapi.Call {
	tb.Helper()
	const items = 172
	call := aipapi.Call{Items: make([]aipapi.Item, 0, items)}
	for i := range items {
		text := small
		if i >= items-slottableCount {
			text = slottable
		}
		call.Items = append(call.Items, aipapi.Item{
			Kind:   aipapi.ItemKindMessage,
			ID:     fmt.Sprintf("msg-%d", i),
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleUser,
			Content: []aipapi.ContentPart{{
				Kind: aipapi.ContentPartText,
				Text: text,
			}},
		})
	}
	return call
}

// BenchmarkProject172Items measures Project's copy cost at the 172-item
// egress scale. The single-part BenchmarkInlineTextEncode/project cannot
// see the whole-call clone; these sub-benchmarks separate the clone cost
// (proportional to call size before #3135) from the per-slot cost
// (proportional to mutated parts after).
func BenchmarkProject172Items(b *testing.B) {
	small := strings.Repeat("ordinary history text ", 8)
	big := strings.Repeat("x", 8<<10)
	for _, tc := range []struct {
		name          string
		slottableText string
		count         int
	}{
		{"mostly-untouched", big, 1},
		{"all-slottable-1k", strings.Repeat("y", 1<<10), 172},
	} {
		b.Run(tc.name, func(b *testing.B) {
			call := projectScaleCall(b, small, tc.slottableText, tc.count)
			projected, fragments, err := Project(b.Context(), call, ChatToolResult)
			if err != nil {
				b.Fatal(err)
			}
			if len(fragments.slots) != tc.count {
				b.Fatalf("slots = %d, want %d", len(fragments.slots), tc.count)
			}
			projectBenchSink = projected
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				projected, fragments, err := Project(b.Context(), call, ChatToolResult)
				if err != nil {
					b.Fatal(err)
				}
				if !fragments.Present() {
					b.Fatal("expected slots")
				}
				projectBenchSink = projected
			}
		})
	}
}
