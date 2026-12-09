package jsonshape_test

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

const scanTextPrefix = `{"input":`

func scanTextLimits() jsonshape.Limits {
	return jsonshape.Limits{
		MaxBytes: 2 << 20, MaxDepth: 8, MaxTokens: 16,
		MaxArrayElems: 4, MaxObjectKeys: 4, MaxStringBytes: 2 << 20,
		MaxKeyBytes: 32, MaxNumberBytes: 32,
	}
}

func TestScannerLongStringChunkParity(t *testing.T) {
	text := strings.Repeat("Please read the file and compare the documented status. \"Quote\"\\path <tag>&. 日本語 🚀\n", 180)
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	doc := []byte(scanTextPrefix + string(encoded) + "}")
	for _, chunkSize := range []int{1, 7, 31, 4096, len(doc)} {
		var decoded strings.Builder
		var spans []jsonshape.Span
		scan := jsonshape.NewPreflightScanner(t.Context(), scanTextLimits(),
			jsonshape.WithStringWriterResolver(func(jsonshape.StringContext) (io.Writer, error) {
				return &decoded, nil
			}),
			jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(func(event jsonshape.Event) error {
				if event.Type == jsonshape.EventString {
					spans = append(spans, event.Span)
				}
				return nil
			})),
		)
		for off := 0; off < len(doc); {
			end := min(len(doc), off+chunkSize)
			if err := scan.Feed(doc[off:end]); err != nil {
				t.Fatalf("chunk=%d offset=%d: %v", chunkSize, off, err)
			}
			off = end
		}
		result, err := scan.Finish()
		if err != nil || result.Bytes != len(doc) || decoded.String() != text {
			t.Fatalf("chunk=%d: incorrect decoded text or byte count: got %d bytes, err=%v", chunkSize, result.Bytes, err)
		}
		want := jsonshape.Span{Offset: int64(len(scanTextPrefix)), Length: int64(len(encoded))}
		if len(spans) != 1 || spans[0] != want {
			t.Fatalf("chunk=%d: spans=%v, want %v", chunkSize, spans, want)
		}
	}
}

func BenchmarkScannerStringRuns(b *testing.B) {
	for _, tc := range []struct{ name, sentence string }{
		{"prose", "Please read the application configuration and compare the documented status with the expected result. "},
		{"escaped-utf8", "Review \"設定\" and check the path C:\\project. <tag>& 🚀\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			text := strings.Repeat(tc.sentence, (512<<10)/len(tc.sentence))
			encoded, err := json.Marshal(text)
			if err != nil {
				b.Fatal(err)
			}
			doc := []byte(scanTextPrefix + string(encoded) + "}")
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for b.Loop() {
				scan := jsonshape.NewPreflightScanner(b.Context(), scanTextLimits())
				for off := 0; off < len(doc); {
					end := min(len(doc), off+(32<<10))
					if err := scan.Feed(doc[off:end]); err != nil {
						b.Fatal(err)
					}
					off = end
				}
				result, err := scan.Finish()
				if err != nil || result.Bytes != len(doc) {
					b.Fatalf("incorrect scan: bytes=%d, err=%v", result.Bytes, err)
				}
			}
		})
	}
}
