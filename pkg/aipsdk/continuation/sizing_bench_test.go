package continuation_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func BenchmarkContinuationSizing(b *testing.B) {
	for _, shape := range []struct {
		name string
		text string
	}{
		{"ASCII", "the quick brown fox jumps over the lazy dog. "},
		{"EscapedUnicode", "世界 ☃\u2028\u2029 \"tool\" <&> \\\n\t"},
	} {
		b.Run(shape.name, func(b *testing.B) {
			for _, size := range []struct {
				name string
				n    int
			}{{"64KiB", 64 << 10}, {"1MiB", 1 << 20}, {"4MiB", 4 << 20}} {
				b.Run(size.name, func(b *testing.B) {
					const partSize = 8192
					text := strings.Repeat(shape.text, partSize/len(shape.text)+1)[:partSize]
					record := continuation.ContinuationRecord{
						Scope:     continuation.Scope{TenantID: "tenant", PrincipalID: "principal"},
						ProfileID: "openai_responses_v1", Terminal: true, Status: continuation.RecordStatusCompleted,
						Policy: continuation.StoragePolicy{TTL: 24 * time.Hour, Limits: continuation.DefaultStorageLimits()},
					}
					for i := range size.n / partSize {
						if i%3 == 2 {
							record.InputItems = append(record.InputItems,
								aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallItem("call", "read", json.RawMessage(`{"path":"README.md"}`))},
								aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call", Name: "read", Output: text}})
						} else {
							record.InputItems = append(record.InputItems, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}})
						}
					}
					record.OutputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Acknowledged."}}}}
					record.MaterializedBytes = continuation.EstimateItemsBytes(record.InputItems) + continuation.EstimateItemsBytes(record.OutputItems)
					b.Run("EstimateItemsBytes", func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							if n := continuation.EstimateItemsBytes(record.InputItems); n < int64(size.n) {
								b.Fatal(n)
							}
						}
					})
					b.Run("RecordSize", func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							if n := continuation.RecordSize(record); n < int64(size.n) {
								b.Fatal(n)
							}
						}
					})
				})
			}
		})
	}
}

func BenchmarkContinuationSizingControls(b *testing.B) {
	prose := strings.Repeat("The build finished with no unexpected diagnostics. ", 165)[:8192]
	logLine := strings.Repeat("INFO loaded configuration for test service; ", 20) + "\n"
	code := "func load(path string) ([]byte, error) {\n\tdata, err := os.ReadFile(path)\n\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"read %q: %w\", path, err)\n\t}\n\treturn data, nil\n}\n"
	for _, shape := range []struct {
		name  string
		text  string
		count int
	}{
		{"Plain", prose, 128},
		{"EarlyNewline", "\n" + prose, 128},
		{"MiddleNewline", prose[:4096] + "\n" + prose[4096:], 128},
		{"LateNewline", prose + "\n", 128},
		{"LateSeparator", prose + "\u2028", 128},
		{"LateInvalid", prose + "\xff", 128},
		{"SparseLog", strings.Repeat(logLine, 10), 128},
		{"DenseCode", strings.Repeat(code, 48), 128},
		{"Unicode", strings.Repeat("世界の設定を読み込みました。", 210), 128},
		{"ShortParts", prose[:512], 2048},
		{"Mixed", "", 128},
		{"SmallTurn", prose[:128], 8},
		{"SingleShort", "Build completed.", 1},
	} {
		b.Run(shape.name, func(b *testing.B) {
			var record continuation.ContinuationRecord
			for i := range shape.count {
				text := shape.text
				if shape.name == "Mixed" {
					text = []string{prose[:128], prose, strings.Repeat(logLine, 10), strings.Repeat(code, 96)}[i%4]
				}
				text = strconv.Itoa(i) + ": " + text
				if i%3 == 0 {
					record.InputItems = append(record.InputItems, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call", Output: text}})
				} else {
					record.InputItems = append(record.InputItems, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}})
				}
			}
			record.OutputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Build completed."}}}}
			wantItems := marshalItemBytes(record.InputItems)
			wantRecord := marshalRecordBytes(record)
			b.Run("EstimateItemsBytes", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if got := continuation.EstimateItemsBytes(record.InputItems); got != wantItems {
						b.Fatalf("size %d want %d", got, wantItems)
					}
				}
			})
			b.Run("RecordSize", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if got := continuation.RecordSize(record); got != wantRecord {
						b.Fatalf("size %d want %d", got, wantRecord)
					}
				}
			})
		})
	}
}
