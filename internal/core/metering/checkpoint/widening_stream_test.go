package checkpoint_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestBillableFingerprint_V2Encoding pins the domain-separated preimage and
// length-framed logical content leaves independently of backing representation.
func TestBillableFingerprint_V2Encoding(t *testing.T) {
	t.Parallel()
	temp := 0.7
	topP := 0.9
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("sys")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello"), {Kind: aipapi.PartJSON, Content: json.RawMessage(`{"a":1}`)}}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "openai", Text: "think", Signature: "sig", Opaque: json.RawMessage(`{"o":true}`)}}}},
		},
		Tools:      []aipapi.ToolDef{{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolChoice: aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired},
		Options:    aipapi.GenerationOptions{Temperature: &temp, TopP: &topP},
	}
	fp, err := checkpoint.BillableFingerprint(call)
	if err != nil {
		t.Fatalf("BillableFingerprint: %v", err)
	}
	const want = "cfd68d8e4d040786c571197eed62f61c9403283fdcc64696754c8ab49dfde89d"
	if string(fp) != want {
		t.Fatalf("fingerprint = %s, want %s", fp, want)
	}

	empty, err := checkpoint.BillableFingerprint(aipapi.Call{})
	if err != nil {
		t.Fatalf("BillableFingerprint(empty): %v", err)
	}
	const wantEmpty = "c4b707c0066345a396e97424048a1481fc822195258618da5441e505cb05f36f"
	if string(empty) != wantEmpty {
		t.Fatalf("empty fingerprint = %s, want %s", empty, wantEmpty)
	}
	f, err := checkpoint.FreezeBillable(call)
	if err != nil || f.Version != 2 {
		t.Fatalf("freeze version=%d: %v", f.Version, err)
	}
	f.Version = 1
	if err := f.AssertNotWidened(call); err != checkpoint.ErrUnmeasuredWidening {
		t.Fatalf("obsolete freeze accepted: %v", err)
	}
}

// TestBillableFingerprintLargeHistoryAllocationsStayBounded is an allocation
// ratchet for the attempt-admission path. The preimage is bounded only by
// request limits, so materializing it as a bias-free string made every attempt
// allocate several times the history size. Streaming through a fixed scratch
// buffer keeps the cost constant and independent of prompt size.
//
//nolint:paralleltest // AllocsPerRun/benchmark allocation counters are process-wide.
func TestBillableFingerprintLargeHistoryAllocationsStayBounded(t *testing.T) {
	const textBytes = 16 << 10 // 64 messages * 16 KiB = 1 MiB of billable text
	call := largeHistoryCall(textBytes)
	var sink []byte
	benchRes := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		b.ReportAllocs()
		for b.Loop() {
			fp, err := checkpoint.BillableFingerprint(call)
			if err != nil {
				b.Fatal(err)
			}
			sink = fp
		}
	})
	if len(sink) == 0 {
		t.Fatal("fingerprint sink empty")
	}
	const maxAllowedBytesPerOp = 64 << 10
	if got := benchRes.AllocedBytesPerOp(); got > maxAllowedBytesPerOp {
		t.Fatalf("BillableFingerprint allocates %d B/op for a 1 MiB history, want <= %d B/op",
			got, maxAllowedBytesPerOp)
	}
}
