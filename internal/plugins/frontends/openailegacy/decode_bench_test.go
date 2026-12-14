package openailegacy

import (
	"fmt"
	"strings"
	"testing"
)

var decodeBenchSink any

func benchLegacyBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","max_tokens":1024,"messages":[`)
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
	b.WriteString(`],"tools":[{"type":"function","function":{"name":"lookup","description":"d","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`)
	return []byte(b.String())
}

func benchLegacyArrayBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","max_tokens":1024,"messages":[`)
	chunk := strings.Repeat("x", 4096)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `{"role":%q,"content":[{"type":"text","text":%q}]}`, role, chunk)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func BenchmarkDecodeContentArray(b *testing.B) {
	body := benchLegacyArrayBody(1 << 20)
	if _, err := DecodeChatRequest(body, DecodeOptions{RouteSelector: "stub:m"}); err != nil {
		b.Fatalf("body does not decode: %v", err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		decoded, err := DecodeChatRequest(body, DecodeOptions{RouteSelector: "stub:m"})
		if err != nil {
			b.Fatal(err)
		}
		decodeBenchSink = decoded
	}
}

// BenchmarkDecode measures the public Chat decode entrypoint on
// reference-shaped bodies at the ladder sizes from #2549.
func BenchmarkDecode(b *testing.B) {
	for _, sz := range []struct {
		name string
		n    int
	}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
		body := benchLegacyBody(sz.n)
		if _, err := DecodeChatRequest(body, DecodeOptions{RouteSelector: "stub:m"}); err != nil {
			b.Fatalf("%s body does not decode: %v", sz.name, err)
		}
		b.Run(sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				decoded, err := DecodeChatRequest(body, DecodeOptions{RouteSelector: "stub:m"})
				if err != nil {
					b.Fatal(err)
				}
				decodeBenchSink = decoded
			}
		})
	}
}
