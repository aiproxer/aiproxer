package source

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkPrepareWatermark2413(b *testing.B) {
	const n = 200
	const size = 1 << 20
	text := strings.Repeat("The quick brown fox jumps over the lazy dog; func main() { fmt.Println(42) }\n", 100)[:size/n]
	items := make([]aipapi.Item, n)
	for i := range items {
		items[i] = textItem("", aipapi.RoleUser, text)
	}
	prior, err := Prepare(b.Context(), Input{Call: prepareCall(items[:n-1]...)})
	if err != nil {
		b.Fatal(err)
	}
	in := Input{Call: prepareCall(items...), Existing: prior.Envelope}
	b.ReportAllocs()
	b.SetBytes(size)
	for b.Loop() {
		got, err := Prepare(b.Context(), in)
		if err != nil || got.HighWatermark.ItemCount != n {
			b.Fatalf("prepare: %v", err)
		}
	}
}
