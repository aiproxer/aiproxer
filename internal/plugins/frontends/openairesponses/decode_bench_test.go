package openairesponses

import (
	"fmt"
	"strings"
	"testing"
)

var decodeBenchSink any

func benchResponsesBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","instructions":`)
	fmt.Fprintf(&b, "%q", strings.Repeat("x", 4096))
	b.WriteString(`,"input":[`)
	chunk := strings.Repeat("x", 4096)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `{"role":%q,"content":%q}`, role, chunk)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// BenchmarkDecode measures Responses create decode on reference-shaped
// bodies at the ladder sizes from #2549. The spanned-evidence variant
// mirrors how the prefix codec drives decode with capture-spanned input
// layout; standalone is the public entrypoint with no capture evidence.
func BenchmarkDecode(b *testing.B) {
	for _, sz := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		body := benchResponsesBody(sz.n)
		if _, err := DecodeCreateRequest(body, DecodeOptions{RouteSelector: "stub:m"}); err != nil {
			b.Fatalf("%s body does not decode: %v", sz.name, err)
		}
		b.Run(sz.name+"/standalone", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := DecodeCreateRequest(body, DecodeOptions{RouteSelector: "stub:m"})
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
		span, items := findInputLayout(b, body)
		b.Run(sz.name+"/spanned-evidence", func(b *testing.B) {
			opts := DecodeOptions{
				RouteSelector:   "stub:m",
				syntaxValidated: true,
				historySpan:     span,
				historyItems:    items,
			}
			carrier := func() bool { return true }
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, _, err := decodeCreateRequest(body, opts, nil, carrier)
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
	}
}
