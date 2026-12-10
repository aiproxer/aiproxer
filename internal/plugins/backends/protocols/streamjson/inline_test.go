package streamjson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func marshalStringTB(tb testing.TB, s string, escapeHTML bool) []byte {
	tb.Helper()
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(escapeHTML)
	if err := e.Encode(s); err != nil {
		tb.Fatal(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// assertSlotRoundTrip projects a one-part call, requires the text to be
// replaced by a marker, then requires skeleton substitution and length
// accounting to reproduce the SDK-style marshal of the original text exactly.
func assertSlotRoundTrip(t *testing.T, projected aipapi.Call, fragments Fragments, makeCall func(aipapi.Call) (string, func(aipapi.Call, string)), original string) {
	t.Helper()
	if !fragments.Present() {
		t.Fatal("expected inline text to be slotted")
	}
	projectedText, set := makeCall(projected)
	if projectedText == original {
		t.Fatal("projected text still carries the inline payload")
	}
	skeleton := marshalStringTB(t, projectedText, fragments.escapeHTML)
	want := marshalStringTB(t, original, fragments.escapeHTML)
	got, err := fragments.Capture(t.Context(), skeleton, len(want)+64)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("capture mismatch: err=%v, got %d bytes want %d", err, len(got), len(want))
	}
	if got := fragments.TextLen(projectedText); got != int64(len(original)) {
		t.Fatalf("TextLen marker = %d, want %d", got, len(original))
	}
	body, err := Prepare(t.Context(), skeleton, fragments)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if body.Len() != int64(len(want)) {
		t.Fatalf("prepared length = %d, want %d", body.Len(), len(want))
	}
	var wire bytes.Buffer
	if err := body.write(t.Context(), &wire); err != nil || !bytes.Equal(wire.Bytes(), want) {
		t.Fatalf("prepared replay mismatch: %v", err)
	}
	_ = set
}

func legacyTextCall(text string) (aipapi.Call, func(aipapi.Call) (string, func(aipapi.Call, string))) {
	return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}}}},
		func(c aipapi.Call) (string, func(aipapi.Call, string)) {
			return c.Messages[0].Parts[0].Text, func(aipapi.Call, string) {}
		}
}

func TestProjectInlineTextSlotting(t *testing.T) {
	invalid := "pre " + string([]byte{0xff, 0xfe}) + " post"
	payloads := map[string]string{
		"plain":    strings.Repeat("x", 300<<10),
		"specials": strings.Repeat("α <>& \" \\ \n\t\u2028\u2029\x00\x1f", 20<<10),
		"invalid":  strings.Repeat("a", 150<<10) + invalid + strings.Repeat("b", 150<<10),
		"marker-shaped": strings.Repeat("y", 100<<10) +
			"__aip_0123456789abcdef0123456789abcdef_0__ __aip_0123456789abcdef0123456789abcdef_1__" +
			strings.Repeat("z", 100<<10),
		"plain-multibyte":      strings.Repeat("αβγ δεζ ", 40<<10),
		"plain-multibyte-html": strings.Repeat("αβγ <>& ", 40<<10),
		"line-separators":      strings.Repeat("a\u2028b\u2029 ", 40<<10),
		"replacement-char":     strings.Repeat("a\ufffdx ", 40<<10),
		"del-char":             strings.Repeat("a\x7fx ", 40<<10),
		"late-quote":           strings.Repeat("x", 300<<10) + `"` + strings.Repeat("y", 1000),
		"whitespace-only":      strings.Repeat(" \t\n\r\u2003", 40<<10),
		"spaces-only":          strings.Repeat(" ", 300<<10),
	}
	formats := map[string]ToolResultFormat{
		"chat": ChatToolResult, "responses": ResponsesToolResult, "messages": MessagesToolResult,
		"openresponses": OpenResponsesToolResult, "gemini": GeminiToolResult,
	}
	for pname, payload := range payloads {
		for fname, format := range formats {
			t.Run(pname+"/"+fname, func(t *testing.T) {
				call, get := legacyTextCall(payload)
				projected, fragments, err := Project(t.Context(), call, format)
				if err != nil {
					t.Fatal(err)
				}
				if pname == "whitespace-only" {
					marker := projected.Messages[0].Parts[0].Text
					if strings.TrimSpace(marker) != "" {
						t.Fatalf("whitespace-only slot marker must itself be whitespace, got %q", marker)
					}
				}
				assertSlotRoundTrip(t, projected, fragments, get, payload)
				// The caller's call must not be mutated by projection.
				if call.Messages[0].Parts[0].Text != payload {
					t.Fatal("Project mutated the caller's inline text")
				}
			})
		}
	}
}

func TestProjectInlineBelowThresholdNoop(t *testing.T) {
	for _, size := range []int{0, 1, 64, 1024} {
		text := strings.Repeat("h", size)
		call, _ := legacyTextCall(text)
		projected, fragments, err := Project(t.Context(), call, ChatToolResult)
		if err != nil {
			t.Fatal(err)
		}
		if fragments.Present() {
			t.Fatalf("size %d: fragments present below threshold", size)
		}
		if got := projected.Messages[0].Parts[0].Text; got != text {
			t.Fatalf("size %d: text changed: %q", size, got)
		}
	}
}

func TestProjectInlineToolResultExclusions(t *testing.T) {
	big := strings.Repeat("r", 200<<10)
	toolText := func(format ToolResultFormat) (aipapi.Call, Fragments) {
		part := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "fn", Text: big}
		call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{part}}}}
		projected, fragments, err := Project(t.Context(), call, format)
		if err != nil {
			t.Fatal(err)
		}
		return projected, fragments
	}
	// Gemini parses tool-result text as a JSON object for FunctionResponse:
	// the text must stay inline there (mirrors the TextBlob exclusion).
	projected, fragments := toolText(GeminiToolResult)
	if fragments.Present() || projected.Messages[0].Parts[0].Text != big {
		t.Fatal("Gemini tool-result text must not be slotted")
	}
	projected, fragments = toolText(ChatToolResult)
	assertSlotRoundTrip(t, projected, fragments, func(c aipapi.Call) (string, func(aipapi.Call, string)) {
		return c.Messages[0].Parts[0].Text, func(aipapi.Call, string) {}
	}, big)

	itemOutput := func(format ToolResultFormat, raw bool) (aipapi.Call, Fragments) {
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "call_1", Name: "fn", Output: big, RawOutput: raw,
		}}}}
		projected, fragments, err := Project(t.Context(), call, format)
		if err != nil {
			t.Fatal(err)
		}
		return projected, fragments
	}
	if projected, fragments = itemOutput(GeminiToolResult, false); fragments.Present() || projected.Items[0].ToolResult.Output != big {
		t.Fatal("Gemini ToolResultItem output must not be slotted (JSON-object parsing)")
	}
	if projected, fragments = itemOutput(ChatToolResult, true); fragments.Present() || projected.Items[0].ToolResult.Output != big {
		t.Fatal("raw ToolResultItem output must not be slotted (#2749 raw semantics are scoped out)")
	}
	projected, fragments = itemOutput(ChatToolResult, false)
	assertSlotRoundTrip(t, projected, fragments, func(c aipapi.Call) (string, func(aipapi.Call, string)) {
		return c.Items[0].ToolResult.Output, func(aipapi.Call, string) {}
	}, big)
}

func TestProjectInlineContentPartFields(t *testing.T) {
	text := strings.Repeat("α <>& ", 30<<10)
	file := strings.Repeat("YWJj", 60<<10)
	refusal := strings.Repeat("no ", 80<<10)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: text},
		{Kind: aipapi.ContentPartRefusal, Refusal: refusal},
		{Kind: aipapi.ContentPartFileRef, FileData: file},
	}}}}
	projected, fragments, err := Project(t.Context(), call, MessagesToolResult)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{text, refusal, file} {
		var got string
		switch i {
		case 0:
			got = projected.Items[0].Content[0].Text
		case 1:
			got = projected.Items[0].Content[1].Refusal
		case 2:
			got = projected.Items[0].Content[2].FileData
		}
		if got == want {
			t.Fatalf("content part %d still carries inline payload", i)
		}
		skeleton := marshalStringTB(t, got, fragments.escapeHTML)
		wantWire := marshalStringTB(t, want, fragments.escapeHTML)
		out, err := fragments.Capture(t.Context(), skeleton, len(wantWire)+64)
		if err != nil || !bytes.Equal(out, wantWire) {
			t.Fatalf("content part %d capture mismatch: %v", i, err)
		}
		if got := fragments.TextLen(got); got != int64(len(want)) {
			t.Fatalf("content part %d TextLen = %d, want %d", i, got, len(want))
		}
	}
}

func TestProjectJoinedInstructionsInlineTrim(t *testing.T) {
	big := strings.Repeat("α <>& ", 20<<10)
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"single-edges", []string{" \t\u2003 " + big + " \u2028\n"}},
		{"left-and-interior", []string{" \t", "\u2003 " + big + "\t ", "\u2028 " + big + " \n", "\u00a0 inline \u2003"}},
		{"right", []string{"\t inline \u2003", "\u00a0 " + big + " \u2028\t", " \u2003"}},
		{"blank-first", []string{strings.Repeat("\u2003\t ", 20<<10), big}},
		{"plain-trim", []string{"   " + strings.Repeat("αβγ ", 40<<10) + "   "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := make([]aipapi.Part, len(tc.parts))
			for i, s := range tc.parts {
				parts[i] = aipapi.TextPart(s)
			}
			call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}}}
			projected, fragments, err := ProjectJoinedInstructions(t.Context(), call, ChatToolResult)
			if err != nil {
				t.Fatal(err)
			}
			if !fragments.Present() {
				t.Fatal("expected joined instructions to slot inline text")
			}
			joined := aipapi.JoinInstructionText(projected.Instructions)
			skeleton := marshalStringTB(t, joined, fragments.escapeHTML)
			want := marshalStringTB(t, aipapi.JoinInstructionText(call.Instructions), fragments.escapeHTML)
			out, err := fragments.Capture(t.Context(), skeleton, len(want)+64)
			if err != nil || !bytes.Equal(out, want) {
				t.Fatalf("joined instructions mismatch: err=%v got %d want %d bytes", err, len(out), len(want))
			}
			body, err := fragments.Measure().Prepare(t.Context(), skeleton)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			if body.Len() != int64(len(want)) {
				t.Fatalf("prepared joined length = %d, want %d", body.Len(), len(want))
			}
		})
	}
}

func TestProjectInlineVerbatimCertification(t *testing.T) {
	plain := strings.Repeat("αβγ x ", 30<<10)
	htmlPlain := strings.Repeat("αβγ <>& ", 30<<10)
	lineSeparators := strings.Repeat("a\u2028b\u2029 ", 30<<10)
	replacementChar := strings.Repeat("a\ufffdx ", 30<<10)
	lateQuote := strings.Repeat("x", 300<<10) + `"`
	invalidUTF8 := strings.Repeat("a", 150<<10) + string([]byte{0xff}) + strings.Repeat("b", 150<<10)
	cases := []struct {
		name string
		text string
		chat bool // certified under ChatToolResult (escapeHTML=false)
		msgs bool // certified under MessagesToolResult (escapeHTML=true)
	}{
		{"plain-multibyte", plain, true, true},
		{"html-chars", htmlPlain, true, false},
		{"line-separators", lineSeparators, false, false},
		{"replacement-char", replacementChar, true, true},
		{"late-quote", lateQuote, false, false},
		{"invalid-utf8", invalidUTF8, false, false},
	}
	for _, tc := range cases {
		for _, format := range []struct {
			name ToolResultFormat
			want bool
		}{{ChatToolResult, tc.chat}, {MessagesToolResult, tc.msgs}, {GeminiToolResult, tc.msgs}} {
			call, _ := legacyTextCall(tc.text)
			_, fragments, err := Project(t.Context(), call, format.name)
			if err != nil {
				t.Fatal(err)
			}
			if len(fragments.slots) != 1 {
				t.Fatalf("%s: got %d slots, want 1", tc.name, len(fragments.slots))
			}
			if got := fragments.slots[0].verbatim; got != format.want {
				t.Fatalf("%s format %d: verbatim = %v, want %v", tc.name, format.name, got, format.want)
			}
		}
	}
	// Blob slots are never certified here: their provenance lives behind
	// aipapi.ContentBlob, so spill-backed text keeps the scan path.
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	payload := strings.Repeat("x", 200<<10)
	source, err := session.Store(strings.NewReader(payload), int64(len(payload)))
	if err != nil || source == nil {
		t.Fatalf("store blob fixture: %v", err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	_, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if len(fragments.slots) != 1 || fragments.slots[0].verbatim {
		t.Fatalf("blob slot must not be verbatim-certified: %+v", fragments.slots)
	}
}

func BenchmarkInlineTextEncode(b *testing.B) {
	for _, size := range []int{1 << 10, 8 << 10, 32 << 10, 64 << 10, 128 << 10, 256 << 10, 1 << 20, 4 << 20} {
		text := strings.Repeat("x", size)
		b.Run(fmt.Sprintf("marshal/%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				_ = marshalStringTB(b, text, true)
			}
		})
		b.Run(fmt.Sprintf("project/%d", size), func(b *testing.B) {
			call, _ := legacyTextCall(text)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				projected, fragments, err := Project(b.Context(), call, GeminiToolResult)
				if err != nil {
					b.Fatal(err)
				}
				skeleton := marshalStringTB(b, projected.Messages[0].Parts[0].Text, fragments.escapeHTML)
				body, err := fragments.Measure().Prepare(b.Context(), skeleton)
				if err != nil {
					b.Fatal(err)
				}
				if body.write != nil {
					if err := body.write(b.Context(), io.Discard); err != nil {
						b.Fatal(err)
					}
				}
				body.Close()
			}
		})
	}
}

// BenchmarkInlineTextVerbatimEncode measures the full project+measure+send
// path at the issue's 1 MiB and 4 MiB reference sizes for certified-plain
// text and for text whose only escapable rune sits at the very end (the
// worst case for failed certification: a full scan at Project, then the
// ordinary scan path).
func BenchmarkInlineTextVerbatimEncode(b *testing.B) {
	for _, size := range []int{1 << 20, 4 << 20} {
		plain := strings.Repeat("αβγ x ", size/9)
		lateQuote := strings.Repeat("x", size-1) + `"`
		for _, tc := range []struct {
			name   string
			format ToolResultFormat
			text   string
		}{
			{"eligible-chat", ChatToolResult, plain},
			{"eligible-messages", MessagesToolResult, plain},
			{"ineligible-late-quote", ChatToolResult, lateQuote},
		} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, size), func(b *testing.B) {
				call, _ := legacyTextCall(tc.text)
				b.SetBytes(int64(len(tc.text)))
				b.ReportAllocs()
				for b.Loop() {
					projected, fragments, err := Project(b.Context(), call, tc.format)
					if err != nil {
						b.Fatal(err)
					}
					skeleton := marshalStringTB(b, projected.Messages[0].Parts[0].Text, fragments.escapeHTML)
					body, err := fragments.Measure().Prepare(b.Context(), skeleton)
					if err != nil {
						b.Fatal(err)
					}
					if body.write != nil {
						if err := body.write(b.Context(), io.Discard); err != nil {
							b.Fatal(err)
						}
					}
					body.Close()
				}
			})
		}
	}
}
