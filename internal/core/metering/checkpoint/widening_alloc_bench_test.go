package checkpoint_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// largeHistoryCall builds a representative coding-agent history whose billable
// text is roughly one MiB. BillableFingerprint runs on the attempt admission
// path (clamp preview and backend open), so its temporary allocation cost is
// paid per attempt and must not scale with the prompt the user already holds.
func largeHistoryCall(textBytes int) aipapi.Call {
	const messages = 64
	body := strings.Repeat("x", textBytes)
	items := make([]aipapi.Item, 0, messages)
	for i := range messages {
		items = append(items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			ID:      fmt.Sprintf("msg-%d", i),
			Status:  aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: body}},
		})
	}
	return aipapi.Call{
		ID:    "bench-fingerprint",
		Items: items,
		Tools: []aipapi.ToolDef{{
			Name:       "read_file",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
	}
}

func BenchmarkBillableFingerprint_largeHistory(b *testing.B) {
	const textBytes = 16 << 10 // 64 messages * 16 KiB = 1 MiB of billable text
	call := largeHistoryCall(textBytes)
	b.SetBytes(int64(textBytes * 64))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := checkpoint.BillableFingerprint(call); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAssertNotWidened_largeHistory(b *testing.B) {
	call := largeHistoryCall(16 << 10)
	b.ReportAllocs()
	for b.Loop() {
		if err := checkpoint.AssertNotWidened(call, call); err != nil {
			b.Fatal(err)
		}
	}
}
