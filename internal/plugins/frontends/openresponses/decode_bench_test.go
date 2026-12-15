package openresponses_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
)

var decodeBenchSink any

func benchOpenResponsesBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"backend:m","instructions":`)
	fmt.Fprintf(&b, "%q", strings.Repeat("x", 4096))
	b.WriteString(`,"input":[`)
	// Keep the item count inside the frontend limit at the largest size.
	chunk := strings.Repeat("x", max(4096, size/512))
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role, kind := "user", "input_text"
		if i%2 == 1 {
			role, kind = "assistant", "output_text"
		}
		fmt.Fprintf(&b, `{"type":"message","role":%q,"content":[{"type":%q,"text":%q}]}`, role, kind, chunk)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// BenchmarkDecode measures the public OpenResponses create decode
// entrypoint on reference-shaped bodies at the ladder sizes from #2549.
func BenchmarkDecode(b *testing.B) {
	opts := openresponses.DecodeCreateOptions{
		Auth:          &mockAuthorizer{authenticated: true},
		RoutePrefixes: []string{"backend"},
	}
	for _, sz := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		body := benchOpenResponsesBody(sz.n)
		if _, err := openresponses.AuthenticateAndDecodeCreate(context.Background(), body, opts); err != nil {
			b.Fatalf("%s body does not decode: %v", sz.name, err)
		}
		b.Run(sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := openresponses.AuthenticateAndDecodeCreate(context.Background(), body, opts)
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
	}
}
