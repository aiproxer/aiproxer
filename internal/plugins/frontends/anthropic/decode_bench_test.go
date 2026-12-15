package anthropic

import (
	"fmt"
	"strings"
	"testing"
)

var decodeBenchSink any

func benchAnthropicBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","max_tokens":1024,"system":`)
	fmt.Fprintf(&b, "%q", strings.Repeat("x", 4096))
	b.WriteString(`,"messages":[`)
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

// BenchmarkDecode measures Anthropic Messages decode on reference-shaped
// bodies at the ladder sizes from #2549. The scanned-evidence variant
// mirrors how the pipe drives decode with completed ingress-scan evidence
// (validated syntax, certified carrier, scanned model value); standalone
// is the public entrypoint with no pipe evidence.
func BenchmarkDecode(b *testing.B) {
	for _, sz := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		body := benchAnthropicBody(sz.n)
		if _, err := DecodeMessageRequest(body, DecodeOptions{RouteSelector: "stub:m"}); err != nil {
			b.Fatalf("%s body does not decode: %v", sz.name, err)
		}
		b.Run(sz.name+"/standalone", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := DecodeMessageRequest(body, DecodeOptions{RouteSelector: "stub:m"})
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
		b.Run(sz.name+"/scanned-evidence", func(b *testing.B) {
			opts := DecodeOptions{
				RouteSelector:     "stub:m",
				syntaxValidated:   true,
				scannedModelRaw:   []byte(`"m"`),
				scannedModelKnown: true,
			}
			carrier := func() bool { return true }
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := decodeMessageRequest(body, opts, carrier)
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
	}
}
