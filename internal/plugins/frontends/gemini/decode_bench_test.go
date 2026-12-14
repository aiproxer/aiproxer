package gemini_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
)

var decodeBenchSink any

func benchGeminiBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"systemInstruction":{"parts":[{"text":`)
	fmt.Fprintf(&b, "%q", strings.Repeat("x", 4096))
	b.WriteString(`}]},"contents":[`)
	chunk := strings.Repeat("x", 4096)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role := "user"
		if i%2 == 1 {
			role = "model"
		}
		fmt.Fprintf(&b, `{"role":%q,"parts":[{"text":%q}]}`, role, chunk)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// BenchmarkDecode measures the public Gemini decode entrypoint on
// reference-shaped bodies at the ladder sizes from #2549.
func BenchmarkDecode(b *testing.B) {
	opts := gemini.DecodeOptions{RouteSelector: "stub:m", Model: "m"}
	for _, sz := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		body := benchGeminiBody(sz.n)
		if _, err := gemini.DecodeGenerateContentRequest(body, opts); err != nil {
			b.Fatalf("%s body does not decode: %v", sz.name, err)
		}
		b.Run(sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := gemini.DecodeGenerateContentRequest(body, opts)
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
	}
}
