package compactiondetect

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// benchmarkEnabledCall builds a representative enabled-continuity history:
// mixed user/assistant canonical items with ordinary prose plus a compaction
// signature marker, sized to the requested byte budget.
func benchmarkEnabledCall(size int) aipapi.Call {
	const items = 200
	const prose = "The quick brown fox jumps over the lazy dog; func main() { fmt.Println(42) }\n"
	perItem := size / items
	body := strings.Repeat(prose, size/len(prose)+1)
	call := aipapi.Call{Items: make([]aipapi.Item, 0, items)}
	for i := range items {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		text := body[i*perItem : (i+1)*perItem]
		if i == items-2 {
			text = text[:perItem-48] + "context summary: decisions and constraints retained"
		}
		call.Items = append(call.Items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    role,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		})
	}
	return call
}

func benchmarkEnabledDetector(b *testing.B, size int) {
	call := benchmarkEnabledCall(size)
	meta := reqMeta("slice03b")
	d := New(Config{})
	b.ReportAllocs()
	b.SetBytes(int64(size))
	for b.Loop() {
		_, open := d.PreviewRequestWithReuse(meta, call)
		if open == nil {
			b.Fatal("preview failed")
		}
		open(meta, call)
	}
}

func BenchmarkEnabledDetectorFacts1MiB(b *testing.B) { benchmarkEnabledDetector(b, 1<<20) }

func BenchmarkEnabledDetectorFacts4MiB(b *testing.B) { benchmarkEnabledDetector(b, 4<<20) }
