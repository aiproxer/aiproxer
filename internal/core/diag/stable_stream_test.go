package diag_test

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func previousCallSum(call *aipapi.Call) [32]byte {
	if call == nil {
		return [32]byte{}
	}
	cp := *call
	cp.ID = ""
	b, err := json.Marshal(cp)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(b)
}

type identitySource struct {
	data  string
	short bool
}

func (s identitySource) Len() int64       { return int64(len(s.data)) }
func (s identitySource) SHA256() [32]byte { return sha256.Sum256([]byte(s.data)) }
func (s identitySource) Open() (io.ReadCloser, error) {
	data := s.data
	if s.short {
		data = data[:len(data)-1]
	}
	return io.NopCloser(identityChunkReader{strings.NewReader(data)}), nil
}

type identityChunkReader struct{ *strings.Reader }

func (r identityChunkReader) Read(p []byte) (int, error) { return r.Reader.Read(p[:min(len(p), 2)]) }

func identityBlob(t *testing.T, data string, short bool) *aipapi.ContentBlob {
	t.Helper()
	b, err := aipapi.NewContentBlob(identitySource{data: data, short: short})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStableCallSum_PreviousByteABI(t *testing.T) {
	text := "<tag>&\x01\t\n\b\f\r\"\\\u2028\u2029🚀\xff"
	raw := json.RawMessage(" { \"z\": [1.50e+02, null], \"a\": \"<&\u2028\u2029\\/\\u003C\xff\" } ")
	ordered := func(parts []aipapi.ContentPart, result *aipapi.ToolResultItem) *aipapi.Call {
		return &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Content: parts}, {Kind: aipapi.ItemKindToolResult, ToolResult: result}}}
	}
	inlineItems := []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: text}, {Kind: aipapi.ContentPartRefusal, Refusal: text}, {Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileData: text}}
	blob := identityBlob(t, text, false)
	rawBlob := identityBlob(t, string(raw), false)
	spilledItems := []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: blob}, {Kind: aipapi.ContentPartRefusal, RefusalBlob: blob}, {Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileDataBlob: blob}}
	for _, tc := range []struct {
		name           string
		call, previous *aipapi.Call
	}{
		{"nil", nil, nil},
		{"zero", &aipapi.Call{}, &aipapi.Call{}},
		{"empty", &aipapi.Call{Items: []aipapi.Item{}, Extensions: map[string]json.RawMessage{}}, &aipapi.Call{Items: []aipapi.Item{}, Extensions: map[string]json.RawMessage{}}},
		{"items-spilled", ordered(spilledItems, &aipapi.ToolResultItem{OutputBlob: blob, Parts: spilledItems, CustomOutputBlob: rawBlob}), ordered(inlineItems, &aipapi.ToolResultItem{Output: text, Parts: inlineItems, CustomOutput: raw})},
		{"empty-blob", ordered(nil, &aipapi.ToolResultItem{OutputBlob: identityBlob(t, "", false), CustomOutputBlob: identityBlob(t, "", false)}), ordered(nil, &aipapi.ToolResultItem{})},
		{"custom-inline-unicode-padding", ordered(nil, &aipapi.ToolResultItem{CustomOutput: json.RawMessage("\u00a0\"ok\"\u00a0")}), nil},
		{"custom-blob-unicode-padding", ordered(nil, &aipapi.ToolResultItem{CustomOutputBlob: identityBlob(t, "\u00a0\"ok\"\u00a0", false)}), nil},
		{"invalid-float", &aipapi.Call{Options: aipapi.GenerationOptions{TopP: new(math.NaN())}}, nil},
		{"empty-reasoning-raw", &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Summary: json.RawMessage{}}}}}}, nil},
		{"decision", &aipapi.Call{Decision: &aipapi.DecisionRequest{Evidence: raw, Questions: []aipapi.DecisionQuestion{{Levels: []json.RawMessage{raw, nil}}}}}, &aipapi.Call{Decision: &aipapi.DecisionRequest{Evidence: raw, Questions: []aipapi.DecisionQuestion{{Levels: []json.RawMessage{raw, nil}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := diag.StableCallSum(tc.call), previousCallSum(tc.previous); got != want {
				t.Fatalf("digest = %x, previous = %x", got, want)
			}
		})
	}
}

func TestStableCallSum_DoesNotAllocatePayloadBuffer(t *testing.T) {
	const size = 2 << 20
	text := strings.Repeat("a", size)
	raw := ` { "key": "` + text + `" } `
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{"inline text", aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}},
		{"spilled text", aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: identityBlob(t, text, false)}}}}}},
		{"raw JSON", aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutput: json.RawMessage(raw)}}}}},
		{"spilled raw JSON", aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: identityBlob(t, raw, false)}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &tc.call
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sum := diag.StableCallSum(call)
			runtime.ReadMemStats(&after)
			if sum == ([32]byte{}) || after.TotalAlloc-before.TotalAlloc >= size/2 {
				t.Fatalf("digest = %x, allocated %d bytes for %d payload bytes", sum, after.TotalAlloc-before.TotalAlloc, size)
			}
		})
	}
}

func TestOrderedMeteringSum_DoesNotCopyPaddedCustomOutput(t *testing.T) {
	const size = 2 << 20
	value := `["` + strings.Repeat("x", size) + `"]`
	padded := strings.Repeat("\u00a0", size/2) + value + strings.Repeat("\u3000", size/3)
	for _, result := range []*aipapi.ToolResultItem{
		{CustomOutput: json.RawMessage(padded)},
		{CustomOutputBlob: identityBlob(t, padded, false)},
	} {
		items := []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: result}}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, ok := diag.OrderedMeteringSum(items, "")
		runtime.ReadMemStats(&after)
		if !ok || after.TotalAlloc-before.TotalAlloc >= size/2 {
			t.Fatalf("fingerprinted=%t, allocated %d bytes for %d payload bytes", ok, after.TotalAlloc-before.TotalAlloc, len(padded))
		}
	}
}

func BenchmarkStableCallSum(b *testing.B) {
	for _, workload := range []struct {
		name string
		size int
	}{{"ordinary", 1024}, {"large", 2 << 20}} {
		call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("a", workload.size)}}}}}
		for _, alg := range []struct {
			name string
			sum  func(*aipapi.Call) [32]byte
		}{{"current", diag.StableCallSum}, {"previous", previousCallSum}} {
			b.Run(workload.name+"/"+alg.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(workload.size))
				for b.Loop() {
					alg.sum(call)
				}
			})
		}
	}
}
