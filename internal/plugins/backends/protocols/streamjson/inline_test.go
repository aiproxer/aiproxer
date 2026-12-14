package streamjson

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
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

func orderedTextCall(text string) (aipapi.Call, func(aipapi.Call) (string, func(aipapi.Call, string))) {
	return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}},
		func(c aipapi.Call) (string, func(aipapi.Call, string)) {
			return c.Items[0].Content[0].Text, func(aipapi.Call, string) {}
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
				call, get := orderedTextCall(payload)
				projected, fragments, err := Project(t.Context(), call, format)
				if err != nil {
					t.Fatal(err)
				}
				if pname == "whitespace-only" {
					marker := projected.Items[0].Content[0].Text
					if strings.TrimSpace(marker) != "" {
						t.Fatalf("whitespace-only slot marker must itself be whitespace, got %q", marker)
					}
				}
				assertSlotRoundTrip(t, projected, fragments, get, payload)
				// The caller's call must not be mutated by projection.
				if call.Items[0].Content[0].Text != payload {
					t.Fatal("Project mutated the caller's inline text")
				}
			})
		}
	}
}

func TestReplacementsOutOfOrderRepeatedAndBlankMarkers(t *testing.T) {
	t.Parallel()
	nonce := strings.Repeat("a", 32)
	m0 := "__aip_" + nonce + "_0__"
	m1 := "__aip_" + nonce + "_1__"
	blank := " \t \t" // whitespace-pattern marker: never contains the normal prefix
	f := Fragments{slots: []fragment{{marker: m0}, {marker: m1}, {marker: blank}}}
	inner := func(m string) []byte { q := marshalStringTB(t, m, true); return q[1 : len(q)-1] }
	var skeleton []byte
	// Record (slot, start) in skeleton order: slot 1 first (out of
	// order), slot 0 twice (repeated), then the blank marker.
	var want []replacement
	appendSpan := func(slot int, m string) {
		start := len(skeleton)
		skeleton = append(skeleton, inner(m)...)
		want = append(want, replacement{start, start + len(inner(m)), slot})
	}
	skeleton = append(skeleton, []byte(`{"x":"`)...)
	appendSpan(1, m1)
	skeleton = append(skeleton, []byte(`","y":"`)...)
	appendSpan(0, m0)
	skeleton = append(skeleton, []byte(`","z":"`)...)
	appendSpan(0, m0)
	skeleton = append(skeleton, []byte(`","w":"`)...)
	appendSpan(2, blank)
	skeleton = append(skeleton, []byte(`"}`)...)
	// A crafted lookalike with the wrong nonce must not match.
	fake := "__aip_" + strings.Repeat("b", 32) + "_0__"
	skeleton = append(skeleton, []byte(`"`+fake+`"`)...)

	spans := f.replacements(skeleton)
	if len(spans) != len(want) {
		t.Fatalf("spans = %v, want %v", spans, want)
	}
	for i := range want {
		if spans[i] != want[i] {
			t.Fatalf("span %d = %+v, want %+v", i, spans[i], want[i])
		}
	}
}

func TestProjectInlineBelowThresholdNoop(t *testing.T) {
	for _, size := range []int{0, 1, 64, 512} {
		text := strings.Repeat("h", size)
		call, _ := orderedTextCall(text)
		projected, fragments, err := Project(t.Context(), call, ChatToolResult)
		if err != nil {
			t.Fatal(err)
		}
		if fragments.Present() {
			t.Fatalf("size %d: fragments present below threshold", size)
		}
		if got := projected.Items[0].Content[0].Text; got != text {
			t.Fatalf("size %d: text changed: %q", size, got)
		}
	}
}

func TestInlineTextEncodeParity(t *testing.T) {
	t.Parallel()
	payloads := []string{
		"plain text 123",
		"quotes \" backslash \\ newline\n tab\t",
		"controls \x00\x01\b\f\x1f\x7f",
		"<>&",
		"\u2028\u2029",
		"αβγ 中文 \U0001f600",
		string([]byte{0xff, 0xfe, 'a', 0x80}),
		strings.Repeat("a\"b\\\\c\nα\u2028<>&", 100),
		// Above the 64 KiB chunk boundary: exercises chunked encode.
		strings.Repeat("a\"b\\\\c\n\t\b\f\x00α\u2028<>&", 3000),
		// Invalid byte run across the chunk boundary.
		strings.Repeat("\x80\xff", 40000),
	}
	for _, escapeHTML := range []bool{false, true} {
		for _, payload := range payloads {
			frag := fragment{text: payload, length: int64(len(payload))}
			var buf bytes.Buffer
			w := bufio.NewWriter(&buf)
			if err := frag.encode(t.Context(), w, escapeHTML); err != nil {
				t.Fatal(err)
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			want := marshalStringTB(t, payload, escapeHTML)
			wantInner := want[1 : len(want)-1]
			if !bytes.Equal(buf.Bytes(), wantInner) {
				t.Fatalf("escapeHTML=%v payload %q: got %q want %q", escapeHTML, payload, buf.Bytes(), wantInner)
			}
			dst, err := frag.appendEncodedInline(t.Context(), nil, payload, escapeHTML)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dst, wantInner) {
				t.Fatalf("escapeHTML=%v payload %q: appendEncodedInline got %q want %q", escapeHTML, payload, dst, wantInner)
			}
		}
	}
	trimmed := fragment{text: "  a\"b  ", leading: 2, trailing: 2, length: 3}
	text, ok := trimmed.inlineText()
	if !ok || text != "a\"b" {
		t.Fatalf("inlineText trimmed = %q, %v", text, ok)
	}
}

func TestProjectInlineVerbatimBelowThreshold(t *testing.T) {
	t.Parallel()
	plain := strings.Repeat("h", 3072)
	call, get := orderedTextCall(plain)
	projected, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	assertSlotRoundTrip(t, projected, fragments, get, plain)
	if call.Items[0].Content[0].Text != plain {
		t.Fatal("Project mutated the caller's inline text")
	}

	escapable := strings.Repeat(`{"k":"v"}`, 400)
	call, _ = orderedTextCall(escapable)
	projected, fragments, err = Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if fragments.Present() {
		t.Fatal("escapable text below the inline threshold must stay in the skeleton")
	}
	if got := projected.Items[0].Content[0].Text; got != escapable {
		t.Fatalf("escapable text changed: %q", got[:16])
	}
}

// EncodedLen (per-item ceilings) populates slot lengths before
// Prepare; Prepare must still fill the fused encode cache so send
// does not re-encode slots it already measured.
func TestLengthMeasurePrepareCachesAfterEncodedLen(t *testing.T) {
	t.Parallel()
	text := strings.Repeat(`{"k":"v"}`, 1000)
	call, _ := orderedTextCall(text)
	projected, fragments, err := Project(t.Context(), call, ChatToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if !fragments.Present() {
		t.Fatal("escapable text at this size must slot")
	}
	skeleton := marshalStringTB(t, projected.Items[0].Content[0].Text, fragments.escapeHTML)
	measure := fragments.Measure()
	if _, err := measure.EncodedLen(t.Context(), skeleton); err != nil {
		t.Fatal(err)
	}
	body, err := measure.Prepare(t.Context(), skeleton)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if len(measure.encoded) == 0 || measure.encoded[0] == nil {
		t.Fatal("Prepare must populate the fused encode cache after EncodedLen")
	}
	var buf bytes.Buffer
	if err := body.write(t.Context(), &buf); err != nil {
		t.Fatal(err)
	}
	want := marshalStringTB(t, text, fragments.escapeHTML)
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("body mismatch: got %q want %q", buf.Bytes(), want)
	}
	if body.Len() != int64(len(want)) {
		t.Fatalf("body length = %d, want %d", body.Len(), len(want))
	}
}

func TestProjectInlineToolResultExclusions(t *testing.T) {
	big := strings.Repeat("r", 200<<10)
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
	projected, fragments := itemOutput(GeminiToolResult, false)
	if fragments.Present() || projected.Items[0].ToolResult.Output != big {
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

func spillBlobForProject(t *testing.T, data string) *aipapi.ContentBlob {
	t.Helper()
	blob, _ := blobfixture.New(t, data)
	return blob
}

func TestProjectGeminiOrderedToolResultBlobsStayUnslotted(t *testing.T) {
	outputBlob := spillBlobForProject(t, `{"result":1}`)
	customBlob := spillBlobForProject(t, `[1,2]`)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "fn", OutputBlob: outputBlob, RawOutput: true}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c2", Name: "fn", CustomOutputBlob: customBlob}},
	}}
	projected, fragments, err := Project(t.Context(), call, GeminiToolResult)
	if err != nil {
		t.Fatal(err)
	}
	if fragments.Present() {
		t.Fatal("Gemini ordered tool-result blobs must not slot; the adapter materializes them for JSON-object parsing")
	}
	result := projected.Items[0].ToolResult
	if result.OutputBlob != outputBlob || result.Output != "" || !result.RawOutput {
		t.Fatalf("Gemini ordered OutputBlob must stay spilled with RawOutput preserved: %+v", result)
	}
	custom := projected.Items[1].ToolResult
	if custom.CustomOutputBlob != customBlob || custom.CustomOutput != nil {
		t.Fatalf("Gemini ordered CustomOutputBlob must stay spilled: %+v", custom)
	}
}

func TestProjectOrderedCustomOutputBlobChatResponses(t *testing.T) {
	const structured = ` [ { "type": "input_text", "text": "custom <>&" } ] `
	for _, format := range []ToolResultFormat{ChatToolResult, ResponsesToolResult} {
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c1", Name: "custom", CustomOutputBlob: spillBlobForProject(t, structured),
		}}}}
		projected, fragments, err := Project(t.Context(), call, format)
		if err != nil {
			t.Fatal(err)
		}
		result := projected.Items[0].ToolResult
		if string(result.CustomOutput) != structured || result.CustomOutputBlob != nil {
			t.Fatalf("format %d: structured custom blob must inline raw exactly like the legacy arm: %q", format, result.CustomOutput)
		}
		if fragments.Present() {
			t.Fatalf("format %d: structured custom blob must not take a string slot", format)
		}
	}
	const decoded = "custom <>&\n"
	quoted := ` "custom <>&\n" `
	for _, format := range []ToolResultFormat{ChatToolResult, ResponsesToolResult} {
		call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c1", Name: "custom", CustomOutputBlob: spillBlobForProject(t, quoted),
		}}}}
		projected, fragments, err := Project(t.Context(), call, format)
		if err != nil {
			t.Fatal(err)
		}
		result := projected.Items[0].ToolResult
		if result.CustomOutputBlob != nil {
			t.Fatalf("format %d: quoted custom blob must be consumed: %+v", format, result)
		}
		var marker string
		if err := json.Unmarshal(result.CustomOutput, &marker); err != nil || !strings.HasPrefix(marker, "__aip_") {
			t.Fatalf("format %d: quoted custom blob must project to a marker string: %q (%v)", format, result.CustomOutput, err)
		}
		if !fragments.Present() {
			t.Fatalf("format %d: quoted custom blob must take a slot", format)
		}
		skeleton := marshalStringTB(t, marker, false)
		want := marshalStringTB(t, decoded, false)
		out, err := fragments.Capture(t.Context(), skeleton, len(want)+64)
		if err != nil || !bytes.Equal(out, want) {
			t.Fatalf("format %d: quoted custom capture mismatch: err=%v got %q want %q", format, err, out, want)
		}
	}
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
			call := aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}},
				Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}}},
			}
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
			call, _ := orderedTextCall(tc.text)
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
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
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
			call, _ := orderedTextCall(text)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				projected, fragments, err := Project(b.Context(), call, GeminiToolResult)
				if err != nil {
					b.Fatal(err)
				}
				skeleton := marshalStringTB(b, projected.Items[0].Content[0].Text, fragments.escapeHTML)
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
				call, _ := orderedTextCall(tc.text)
				b.SetBytes(int64(len(tc.text)))
				b.ReportAllocs()
				for b.Loop() {
					projected, fragments, err := Project(b.Context(), call, tc.format)
					if err != nil {
						b.Fatal(err)
					}
					skeleton := marshalStringTB(b, projected.Items[0].Content[0].Text, fragments.escapeHTML)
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
