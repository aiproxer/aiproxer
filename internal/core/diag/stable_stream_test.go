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
	message := func(part aipapi.Part) *aipapi.Call {
		name := text
		return &aipapi.Call{
			ID: "supplied", Session: aipapi.SessionRef{AuthoritativeSessionID: "session", Metadata: map[string]string{"ignored": "secret"}},
			Instructions:         []aipapi.Message{{Role: aipapi.RoleSystem, Parts: nil}},
			Messages:             []aipapi.Message{{Role: aipapi.RoleUser, Name: &name, Parts: []aipapi.Part{part}, Metadata: map[string]string{"ignored": "secret"}}},
			Options:              aipapi.GenerationOptions{TopP: new(1e-7), Temperature: new(math.Copysign(0, -1)), StopSequences: []string{}, LogitBias: new(map[string]int64{})},
			Tools:                []aipapi.ToolDef{{Name: text, Parameters: raw}},
			Extensions:           map[string]json.RawMessage{"z": nil, "<&": raw, "a": []byte(`true`)},
			Invocation:           aipapi.Invocation{DeliveryMode: aipapi.DeliveryModeStreaming, ClientUserAgent: "ignored"},
			MaxPendingWireEvents: 1, StructuralCause: "ignored",
		}
	}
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
		{"empty", &aipapi.Call{Items: []aipapi.Item{}, Messages: []aipapi.Message{}, Extensions: map[string]json.RawMessage{}}, &aipapi.Call{Items: []aipapi.Item{}, Messages: []aipapi.Message{}, Extensions: map[string]json.RawMessage{}}},
		{"legacy", message(aipapi.Part{Kind: aipapi.PartToolResult, Text: text, Content: raw}), message(aipapi.Part{Kind: aipapi.PartToolResult, Text: text, Content: raw})},
		{"legacy-spilled", message(aipapi.Part{Kind: aipapi.PartToolResult, TextBlob: blob, ContentBlob: rawBlob}), message(aipapi.Part{Kind: aipapi.PartToolResult, Text: text, Content: raw})},
		{"items-spilled", ordered(spilledItems, &aipapi.ToolResultItem{OutputBlob: blob, Parts: spilledItems, CustomOutputBlob: rawBlob}), ordered(inlineItems, &aipapi.ToolResultItem{Output: text, Parts: inlineItems, CustomOutput: raw})},
		{"empty-blob", ordered(nil, &aipapi.ToolResultItem{OutputBlob: identityBlob(t, "", false), CustomOutputBlob: identityBlob(t, "", false)}), ordered(nil, &aipapi.ToolResultItem{})},
		{"custom-inline-unicode-padding", ordered(nil, &aipapi.ToolResultItem{CustomOutput: json.RawMessage("\u00a0\"ok\"\u00a0")}), nil},
		{"custom-blob-unicode-padding", ordered(nil, &aipapi.ToolResultItem{CustomOutputBlob: identityBlob(t, "\u00a0\"ok\"\u00a0", false)}), nil},
		{"short-blob", message(aipapi.Part{Kind: aipapi.PartText, TextBlob: identityBlob(t, text, true)}), nil},
		{"conflicting-blob", message(aipapi.Part{Kind: aipapi.PartText, Text: text, TextBlob: blob}), nil},
		{"unsupported-blob", message(aipapi.Part{Kind: aipapi.PartFileRef, TextBlob: blob}), nil},
		{"invalid-raw", message(aipapi.Part{Kind: aipapi.PartToolResult, Content: []byte(`1 2`)}), nil},
		{"invalid-raw-blob", message(aipapi.Part{Kind: aipapi.PartToolResult, ContentBlob: identityBlob(t, `1 2`, false)}), nil},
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

func FuzzStableCallSum_PreviousByteABI(f *testing.F) {
	for _, seed := range []string{` { "k":["\/", 1e+20, true, null], "k":false } `, `"\uD800\uD800\uDC00"`, "\"<>&\u2028\u2029🚀\xff\"", `1 2`, `{`, ""} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1024 {
			t.Skip()
		}
		call := &aipapi.Call{Messages: []aipapi.Message{{Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, Text: string(data), Content: data}}}}}
		if len(data) == 0 {
			call.Messages[0].Parts[0].Content = nil
		}
		want := previousCallSum(call)
		if got := diag.StableCallSum(call); got != want {
			t.Fatalf("inline digest = %x, previous = %x", got, want)
		}
		blob := identityBlob(t, string(data), false)
		call.Messages[0].Parts[0] = aipapi.Part{Kind: aipapi.PartToolResult, TextBlob: blob, ContentBlob: blob}
		if got := diag.StableCallSum(call); got != want {
			t.Fatalf("blob digest = %x, previous = %x", got, want)
		}
	})
}

func TestStableCallSum_DoesNotAllocatePayloadBuffer(t *testing.T) {
	const size = 2 << 20
	text := strings.Repeat("a", size)
	raw := ` { "key": "` + text + `" } `
	for _, tc := range []struct {
		name string
		part aipapi.Part
	}{
		{"inline text", aipapi.TextPart(text)},
		{"spilled text", aipapi.Part{Kind: aipapi.PartText, TextBlob: identityBlob(t, text, false)}},
		{"raw JSON", aipapi.Part{Kind: aipapi.PartToolResult, Content: []byte(raw)}},
		{"spilled raw JSON", aipapi.Part{Kind: aipapi.PartToolResult, ContentBlob: identityBlob(t, raw, false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{tc.part}}}}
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
		call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(strings.Repeat("a", workload.size))}}}}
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
