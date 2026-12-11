package compactiondetect

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkRequestFacts2413(b *testing.B) {
	const n = 200
	const size = 1 << 20
	text := strings.Repeat("The quick brown fox jumps over the lazy dog; func main() { fmt.Println(42) }\n", 100)[:size/n]
	call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("You are a coding agent.")}}}}
	for i := range n {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}})
	}
	meta := reqMeta("benchmark")
	b.Run("before", func(b *testing.B) {
		d := New(Config{})
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			d.PreviewRequest(meta, call)
			d.RequestOpened(meta, call)
		}
	})
	b.Run("after", func(b *testing.B) {
		d := New(Config{})
		b.ReportAllocs()
		b.SetBytes(size)
		for b.Loop() {
			_, open := d.PreviewRequestWithReuse(meta, call)
			if open == nil {
				b.Fatal("preview failed")
			}
			open(meta, call)
		}
	})
}
