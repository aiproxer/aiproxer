package jsoncodec_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type benchmarkWire struct {
	Model    string            `json:"model"`
	Messages []json.RawMessage `json:"messages"`
	Stream   bool              `json:"stream"`
}

func BenchmarkUnmarshalFresh(b *testing.B) {
	benchmarkUnmarshalFresh(b, jsoncodec.Unmarshal)
}

func BenchmarkUnmarshalValidated(b *testing.B) {
	benchmarkUnmarshalFresh(b, jsoncodec.UnmarshalValidated)
}

func benchmarkUnmarshalFresh(b *testing.B, decode func([]byte, any) error) {
	for _, size := range []int{16384, 565375, 1775490} {
		for _, escaped := range []bool{false, true} {
			unit := "ordinary fixture content. "
			if escaped {
				unit = "escaped \"value\"\n\t世界 <&>. "
			}
			text := strings.Repeat(unit, size/len(unit))
			content, err := json.Marshal(text)
			if err != nil {
				b.Fatal(err)
			}
			body := []byte(`{"model":"fixture","messages":[{"role":"user","content":` + string(content) + `}],"stream":true}`)
			for _, bad := range []bool{false, true} {
				data := body
				if bad {
					data = append(append([]byte(nil), body...), ']')
				}
				b.Run(fmt.Sprintf("bytes=%d/escaped=%t/malformed=%t", size, escaped, bad), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(data)))
					for b.Loop() {
						var wire benchmarkWire
						err := decode(data, &wire)
						if (err != nil) != bad {
							b.Fatalf("unexpected result: %v", err)
						}
						if !bad && len(wire.Messages) != 1 {
							b.Fatal("missing message")
						}
						if bad && wire.Messages != nil {
							b.Fatal("malformed input mutated destination")
						}
					}
				})
			}
		}
	}
}

type benchmarkGatedWire struct {
	Model    string            `json:"model"`
	Messages []json.RawMessage `json:"messages"`
	Stream   bool              `json:"stream"`
	Created  time.Time         `json:"created"`
}

// A custom unmarshaler sends the destination to stdlib. The facade must not add
// a scan that stdlib repeats, so both sides should track each other.
func BenchmarkUnmarshalGatedDestination(b *testing.B) {
	data := []byte(`{"model":"fixture","messages":[{"role":"user","content":"` + strings.Repeat("x", 256<<10) + `"}],"stream":true,"created":"2026-01-02T03:04:05Z"}`)
	run := func(b *testing.B, decode func([]byte, any) error) {
		b.ReportAllocs()
		b.SetBytes(int64(len(data)))
		for b.Loop() {
			var wire benchmarkGatedWire
			if err := decode(data, &wire); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("facade", func(b *testing.B) { run(b, jsoncodec.Unmarshal) })
	b.Run("stdlib", func(b *testing.B) { run(b, json.Unmarshal) })
}
