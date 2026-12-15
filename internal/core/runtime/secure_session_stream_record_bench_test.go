package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// BenchmarkStreamEventWire_typicalDelta measures the secure-session wire
// snapshot rendering for the steady-state 40-byte text delta recorded per
// released event.
func BenchmarkStreamEventWire_typicalDelta(b *testing.B) {
	ev := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "0123456789abcdefghijklmnopqrstuvwxyzABCD"}
	b.ReportAllocs()
	for b.Loop() {
		if got := streamEventWireJSON(ev); len(got) == 0 {
			b.Fatal("empty wire")
		}
	}
}
