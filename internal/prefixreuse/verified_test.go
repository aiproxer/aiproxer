package prefixreuse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestValueOwner_ReferenceFieldsRequireExplicitHandling(t *testing.T) {
	for _, tc := range []struct {
		typ    reflect.Type
		fields string
	}{
		{reflect.TypeFor[aipapi.Message](), "Role Parts Name Metadata"},
		{reflect.TypeFor[aipapi.MessageEnvelope](), "GroupID Origin Role Name Metadata"},
		{reflect.TypeFor[aipapi.Part](), "Kind Text TextBlob ChatRefusalContent ImageRef ImageMIME FileRef FileMIME FileName ToolCallID ToolName Content ContentBlob Reasoning ProviderToolItemID"},
		{reflect.TypeFor[aipapi.ReasoningPart](), "Dialect ID Status Text Signature Opaque Summary Content EncryptedContent"},
	} {
		t.Run(tc.typ.Name(), func(t *testing.T) {
			handled := make(map[string]bool)
			for _, name := range strings.Fields(tc.fields) {
				handled[name] = true
			}
			for i := range tc.typ.NumField() {
				field := tc.typ.Field(i)
				switch field.Type.Kind() {
				case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
					continue
				}
				if !handled[field.Name] {
					t.Errorf("valueOwner must clone or refuse new reference-bearing field %s.%s (%s)", tc.typ.Name(), field.Name, field.Type)
				}
				delete(handled, field.Name)
			}
			if len(handled) != 0 {
				t.Errorf("ownership guard lists absent fields: %v", handled)
			}
		})
	}
}

func testView(items ...string) HistoryView {
	raw := "[" + strings.Join(items, ",") + "]"
	spans := make([]jsonshape.Span, len(items))
	offset := int64(1)
	for i, item := range items {
		spans[i] = jsonshape.Span{Offset: offset, Length: int64(len(item))}
		offset += int64(len(item)) + 1
	}
	return HistoryView{Source: strings.NewReader(raw), Size: int64(len(raw)), Spans: spans, Present: true}
}

func seedDecoded(t *testing.T, f *fixture, view HistoryView, items []DecodedItem) {
	t.Helper()
	c, ok := f.s.StageDecoded(t.Context(), input(1), view, items)
	if !ok {
		t.Fatal("eligible decoded history refused")
	}
	t.Cleanup(c.Discard)
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("decoded publication refused")
	}
}

func messageItem(index int, text string) DecodedItem {
	return DecodedItem{SourceIndex: index, Outcome: DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}}}
}

func TestLease_RevocationPreventsRetainedRead(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	f.seed(t, 1, "private history")
	l := f.acquire(t, 2)
	f.allowed.Store(false)
	if got := l.CopyHistory(t.Context(), input(2)); got != nil {
		t.Fatalf("revoked lease exposed %q", got)
	}
}

func TestLease_CompleteBytesCutOffAtFirstChangedSourceItem(t *testing.T) {
	const a = `{"role":"user","content":"one"}`
	const skip = `{"role":"assistant"}`
	const b = `{"role":"user","content":"two"}`
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a, skip, b), []DecodedItem{messageItem(0, "one"), {SourceIndex: 1, Outcome: OmittedEmptyAssistant}, messageItem(2, "two")})
	l := f.acquire(t, 2)
	for _, tc := range []struct {
		name  string
		items []string
		want  int
	}{
		{"append", []string{a, skip, b, a}, 3},
		{"same length changed bytes", []string{strings.Replace(a, "one", "ONE", 1), skip, b}, 0},
		{"edit middle omitted item", []string{a, `{"role":"assistant","content":"new"}`, b}, 1},
		{"reorder", []string{a, b, skip}, 1},
		{"truncate", []string{a}, 1},
		{"empty history", nil, 0},
		{"reserialization", []string{a, `{ "role":"assistant"}`, b}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := l.Verify(t.Context(), input(2), testView(tc.items...))
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Items) != tc.want || got.SourceCount != len(tc.items) || got.RetainedSourceCount != 3 || !got.Present {
				t.Fatalf("prefix=%+v want matched=%d source=%d", got, tc.want, len(tc.items))
			}
			if tc.want >= 2 && (got.Items[1].SourceIndex != 1 || got.Items[1].Outcome != OmittedEmptyAssistant || got.Items[2].SourceIndex != 2) {
				t.Fatalf("skipped source coverage lost: %+v", got.Items)
			}
		})
	}
}

func TestStore_DecodedCopiesDetachAllFiniteBackingAndPreservePresence(t *testing.T) {
	name := strings.Clone("participant")
	m := aipapi.Message{Role: aipapi.RoleAssistant, Name: &name, Parts: []aipapi.Part{
		{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: strings.Clone("thought"), Signature: strings.Clone("signature"), Opaque: []byte(`{"x":1}`), Summary: []byte{}, SummaryPresent: true, Content: nil, ContentPresent: true, EncryptedContent: []byte(`null`), EncryptedContentPresent: true}},
		{Kind: aipapi.PartToolResult, Text: strings.Clone("result"), ToolCallID: strings.Clone("call"), ToolName: strings.Clone("tool"), Content: []byte(`{"answer":42}`), CustomTool: true, ProviderToolItemID: strings.Clone("provider-id")},
		{Kind: aipapi.PartFileRef, FileRef: strings.Clone("ref"), FileMIME: strings.Clone("application/pdf"), FileName: strings.Clone("report.pdf"), ImageRef: strings.Clone("image"), ImageMIME: strings.Clone("image/png"), ChatRefusalContent: aipapi.ChatRefusalContentNull},
	}}
	// The fixture exercises representation copying, not canonical validation.
	emptyName := ""
	items := []DecodedItem{{SourceIndex: 0, Outcome: DecodedMessage, Message: m}, {SourceIndex: 1, Outcome: DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{}, Name: &emptyName}}, {SourceIndex: 2, Outcome: DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleTool}}, {SourceIndex: 3, Outcome: OmittedMalformedHistory}}
	view := testView(`{"first":1}`, `{"second":2}`, `{"third":3}`, `{"skip":4}`)
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, view, items)
	wantData := int64(4*unsafe.Sizeof(historyItem{}) + 3*unsafe.Sizeof(aipapi.Part{}) + 2*unsafe.Sizeof(string("")) + unsafe.Sizeof(aipapi.ReasoningPart{}))
	for _, value := range []string{
		`{"first":1}`, `{"second":2}`, `{"third":3}`, `{"skip":4}`,
		"assistant", "participant", "reasoning", "openai.chat.reasoning_text.v1", "thought", "signature", `{"x":1}`, `null`,
		"tool_result", "result", "call", "tool", `{"answer":42}`, "provider-id",
		"file_ref", "ref", "application/pdf", "report.pdf", "image", "image/png", "null", "user", "tool",
	} {
		wantData += int64(len(value))
	}
	wantCharge := storeBytes + entryBytes + segmentBytes + segmentPtrBytes + wantData + int64(len(f.scope.Key)+len(f.scope.ALegID))
	if got := f.b.Stats().Bytes; got != wantCharge {
		t.Fatalf("structured retained charge=%d want %d", got, wantCharge)
	}
	l := f.acquire(t, 2)
	first, err := l.Verify(t.Context(), input(2), view)
	if err != nil || !reflect.DeepEqual(first.Items, items) {
		t.Fatalf("copy fidelity: %+v err=%v", first.Items, err)
	}
	// The staged entry owns compact string copies (staging clones text);
	// the verified copy shares those immutable strings with the entry.
	// Detachment is proven by the mutation checks below, which reassign
	// string fields and write []byte elements through the cloned graph.
	if first.Items[0].Message.Parts[0].Reasoning.Text != "thought" || *first.Items[0].Message.Name != "participant" {
		t.Fatalf("staged string values changed: %q %q", first.Items[0].Message.Parts[0].Reasoning.Text, *first.Items[0].Message.Name)
	}
	retainedItem, ok := itemAt(l.entry.segs, 0)
	if !ok {
		t.Fatal("staged entry lost its first item")
	}
	// Verified egress shares the entry's already-compact immutable strings,
	// and staging owns copies detached from the producer's strings.
	if unsafe.StringData(first.Items[0].Message.Parts[0].Reasoning.Text) != unsafe.StringData(retainedItem.decoded.Message.Parts[0].Reasoning.Text) || unsafe.StringData(*first.Items[0].Message.Name) != unsafe.StringData(*retainedItem.decoded.Message.Name) {
		t.Fatal("verified egress did not share staged entry strings")
	}
	if unsafe.StringData(retainedItem.decoded.Message.Parts[0].Reasoning.Text) == unsafe.StringData(m.Parts[0].Reasoning.Text) || unsafe.StringData(*retainedItem.decoded.Message.Name) == unsafe.StringData(name) {
		t.Fatal("staged entry retained producer string backing")
	}
	// Mutate both original input and returned current-request backing.
	name = "changed original"
	m.Parts[0].Reasoning.Opaque[0] = 'X'
	m.Parts[1].Content[0] = 'X'
	first.Items[0].Message.Parts[0].Reasoning.Opaque[1] = 'Y'
	first.Items[0].Message.Parts[0].Reasoning.Summary = append(first.Items[0].Message.Parts[0].Reasoning.Summary, 'Y')
	first.Items[0].Message.Parts[1].Content[1] = 'Y'
	*first.Items[0].Message.Name = "changed output"
	first.Items[0].Message.Parts[2].FileName = "changed file"
	again, err := l.Verify(t.Context(), input(2), view)
	if err != nil {
		t.Fatal(err)
	}
	got := again.Items[0].Message
	if *got.Name != "participant" || string(got.Parts[0].Reasoning.Opaque) != `{"x":1}` || string(got.Parts[1].Content) != `{"answer":42}` || got.Parts[2].FileName != "report.pdf" {
		t.Fatalf("shared mutable backing: %+v", got)
	}
	l.Release()
	f.s.Close()
	if got.Parts[0].Reasoning.Text != "thought" || string(got.Parts[1].Content) != `{"answer":42}` {
		t.Fatal("request copy depended on retained lifetime")
	}
	if f.b.Stats() != (BudgetStats{}) {
		t.Fatal("decoded retention leaked charges")
	}
}

// Trimmed producer strings (for example a whitespace-padded tool-call ID)
// are substrings whose backing is far larger than the charged length.
// The staged entry must retain a compact copy, because charges cover
// string capacities (budget.go), not just visible lengths.
func TestStore_StagedEntryDoesNotRetainOversizedStringBacking(t *testing.T) {
	padded := strings.Repeat(" ", 1<<20) + "thought"
	short := strings.TrimSpace(padded)
	if short != "thought" {
		t.Fatalf("fixture short=%q", short)
	}
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(`{"role":"user","content":"thought"}`), []DecodedItem{messageItem(0, short)})
	l := f.acquire(t, 2)
	item, ok := itemAt(l.entry.segs, 0)
	if !ok {
		t.Fatal("staged entry lost its first item")
	}
	retained := item.decoded.Message.Parts[0].Text
	if retained != short {
		t.Fatalf("retained text=%q want %q", retained, short)
	}
	parentStart := uintptr(unsafe.Pointer(unsafe.StringData(padded)))
	retainedPtr := uintptr(unsafe.Pointer(unsafe.StringData(retained)))
	if retainedPtr >= parentStart && retainedPtr < parentStart+uintptr(len(padded)) {
		t.Fatalf("staged entry retains oversized request backing: charged %d bytes, backing is %d bytes", len(retained), len(padded))
	}
}

// Appended-suffix staging (fillSuffix via StageDecodedFrom) must compact
// strings exactly like full staging: a trimmed suffix string is a substring
// of a much larger producer allocation, and the staged entry charges only
// the visible length.
func TestStore_AppendedSuffixDoesNotRetainOversizedStringBacking(t *testing.T) {
	padded := strings.Repeat(" ", 1<<20) + "thought"
	short := strings.TrimSpace(padded)
	if short != "thought" {
		t.Fatalf("fixture short=%q", short)
	}
	const a = `{"role":"user","content":"alpha"}`
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(a), []DecodedItem{messageItem(0, "alpha")})
	current := testView(a, `{"role":"user","content":"thought"}`)
	decoded := []DecodedItem{messageItem(0, "alpha"), messageItem(1, short)}
	l := f.acquire(t, 2)
	if got, err := l.Verify(t.Context(), input(2), current); err != nil || len(got.Items) != 1 {
		t.Fatalf("prefix=%d err=%v want the seeded item", len(got.Items), err)
	}
	base, ok := l.Base()
	if !ok {
		t.Fatal("verified base pin refused")
	}
	c, ok := f.s.StageDecodedFrom(t.Context(), input(2), current, decoded, base)
	base.Release()
	if !ok {
		t.Fatal("delta staging refused")
	}
	t.Cleanup(c.Discard)
	item, ok := itemAt(c.entry.segs, 1)
	if !ok {
		t.Fatal("staged entry lost its appended item")
	}
	retained := item.decoded.Message.Parts[0].Text
	if retained != short {
		t.Fatalf("retained suffix text=%q want %q", retained, short)
	}
	parentStart := uintptr(unsafe.Pointer(unsafe.StringData(padded)))
	retainedPtr := uintptr(unsafe.Pointer(unsafe.StringData(retained)))
	if retainedPtr >= parentStart && retainedPtr < parentStart+uintptr(len(padded)) {
		t.Fatalf("appended suffix retains oversized request backing: charged %d bytes, backing is %d bytes", len(retained), len(padded))
	}
	if !f.s.Publish(t.Context(), c) {
		t.Fatal("delta publication refused")
	}
	l.Release()
	next := f.acquire(t, 3)
	got, err := next.Verify(t.Context(), input(3), current)
	next.Release()
	if err != nil || len(got.Items) != 2 {
		t.Fatalf("verify=%d err=%v", len(got.Items), err)
	}
	if unsafe.StringData(got.Items[1].Message.Parts[0].Text) != unsafe.StringData(retained) {
		t.Fatal("verified egress did not share staged suffix strings")
	}
}

type readAtFunc func([]byte, int64) (int, error)

func (f readAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

func TestLease_ReadAndProofFailuresDiscardWholePrefix(t *testing.T) {
	for _, failure := range []string{"read", "cancel", "revoke", "scope", "generation", "deadline", "retire", "request"} {
		t.Run(failure, func(t *testing.T) {
			f := setup(t, nil, 1<<20, 8, time.Minute)
			f.start(t)
			view := testView(`{"a":1}`, `{"b":2}`)
			seedDecoded(t, f, view, []DecodedItem{messageItem(0, "a"), messageItem(1, "b")})
			l := f.acquire(t, 2)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			base := view.Source
			view.Source = readAtFunc(func(p []byte, off int64) (int, error) {
				// Calling Stats and retirement here would deadlock under the store lock.
				_ = f.s.Stats()
				if off >= view.Spans[1].Offset {
					switch failure {
					case "read":
						return 0, io.ErrUnexpectedEOF
					case "cancel":
						cancel()
					case "revoke":
						f.allowed.Store(false)
					case "scope":
						f.scope.Key = "another-route"
					case "generation":
						original := f.probe
						f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
							p, ok := original(ctx, in)
							p.Generation++
							return p, ok
						}
					case "deadline":
						f.advance(time.Hour)
					case "retire":
						f.s.RetireALeg("leg")
					case "request":
						original := f.probe
						f.probe = func(ctx context.Context, in ProbeInput) (ScopeProof, bool) {
							p, ok := original(ctx, in)
							p.Request = input(999).Request
							return p, ok
						}
					}
				}
				return base.ReadAt(p, off)
			})
			got, err := l.Verify(ctx, input(2), view)
			if err == nil || !reflect.DeepEqual(got, VerifiedPrefix{}) {
				t.Fatalf("%s exposed partial data: %+v err=%v", failure, got, err)
			}
		})
	}
}

func TestStore_UnsupportedOrIncompleteDecodedCoverageStaysCold(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"a":1}`)
	for _, item := range []DecodedItem{
		{SourceIndex: 1, Outcome: DecodedMessage},
		{SourceIndex: 0, Outcome: 99},
		{SourceIndex: 0, Outcome: OmittedEmptyAssistant, Message: aipapi.Message{Role: aipapi.RoleAssistant}},
		{SourceIndex: 0, Outcome: DecodedMessage, Message: aipapi.Message{Metadata: map[string]string{}}},
		{SourceIndex: 0, Outcome: DecodedMessage, Message: aipapi.Message{Parts: []aipapi.Part{{TextBlob: &aipapi.ContentBlob{}}}}},
		{SourceIndex: 0, Outcome: DecodedMessage, Message: aipapi.Message{Parts: []aipapi.Part{{ContentBlob: &aipapi.ContentBlob{}}}}},
	} {
		before := f.b.Stats()
		if c, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item}); ok {
			c.Discard()
			t.Fatal("unprovable backing/coverage retained")
		}
		if f.b.Stats() != before {
			t.Fatal("refusal changed retained charges")
		}
	}
	if c, ok := f.s.StageDecoded(t.Context(), input(1), view, nil); ok {
		c.Discard()
		t.Fatal("missing source coverage retained")
	}
	view.Source = readAtFunc(func([]byte, int64) (int, error) { return 0, io.ErrUnexpectedEOF })
	before := f.b.Stats()
	if c, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{messageItem(0, "a")}); ok {
		c.Discard()
		t.Fatal("failed reader staged partial history")
	}
	if f.b.Stats() != before {
		t.Fatal("failed stage leaked reservation")
	}
}

func TestStore_ReaderPanicCannotStrandStagedDecodedReservation(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{}`)
	view.Source = readAtFunc(func([]byte, int64) (int, error) { panic("reader fault") })
	before := f.b.Stats()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("fixture did not exercise reader panic")
			}
		}()
		f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{messageItem(0, "a")})
	}()
	if got := f.b.Stats(); got != before {
		t.Fatalf("reader panic stranded staged reservation: %+v -> %+v", before, got)
	}
}

func TestStore_DecodedReservationIncludesFixedBackingAndLivePins(t *testing.T) {
	// One item with role "user", name "n", one text part with kind "text"
	// and text "payload" (7 bytes); raw item "{}" (2 bytes).
	name := "n"
	item := messageItem(0, "payload")
	item.Message.Name = &name
	data := int64(unsafe.Sizeof(historyItem{})) + int64(unsafe.Sizeof(aipapi.Part{})) + int64(unsafe.Sizeof(name)) + 4 + 1 + 4 + 7 + 2
	limit := storeBytes + entryBytes + candidateBytes + segmentBytes + segmentPtrBytes + data
	budget, err := NewBudget(limit+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, budget, limit, 4, time.Minute)
	f.start(t)
	c, ok := f.s.StageDecoded(t.Context(), input(1), testView(`{}`), []DecodedItem{item})
	if !ok {
		t.Fatal("exact decoded reservation refused")
	}
	if f.b.Stats().Bytes != limit {
		t.Fatalf("decoded charge=%d want %d", f.b.Stats().Bytes, limit)
	}
	c.Discard()
	if f.b.Stats().Bytes != storeBytes {
		t.Fatal("discard did not release all decoded backing")
	}
	shortBudget, err := NewBudget(limit-1+storeBytes, 4)
	if err != nil {
		t.Fatal(err)
	}
	short := setup(t, shortBudget, limit-1, 4, time.Minute)
	short.start(t)
	if c, ok := short.s.StageDecoded(t.Context(), input(2), testView(`{}`), []DecodedItem{item}); ok {
		c.Discard()
		t.Fatal("one-byte-short decoded budget overcommitted")
	}
	f.s.Close()
	f = setup(t, nil, 1<<20, 4, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(`{}`), []DecodedItem{item})
	l := f.acquire(t, 2)
	retained := f.b.Stats()
	f.s.RetireALeg("leg")
	if f.b.Stats() != retained {
		t.Fatal("retirement released pinned decoded data")
	}
	if _, err := l.Verify(t.Context(), input(2), testView(`{}`)); !errors.Is(err, ErrUnavailable) {
		t.Fatal("retired lease read permitted")
	}
	f.s.Close()
	l.Release()
	if f.b.Stats() != (BudgetStats{}) {
		t.Fatal("last decoded reader did not release exact charge")
	}
}

func TestLease_InvalidViewsAndOtherRequestNeverReadRetainedData(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{}`)
	seedDecoded(t, f, view, []DecodedItem{messageItem(0, "a")})
	l := f.acquire(t, 2)
	if raw := l.CopyHistory(t.Context(), input(3)); raw != nil {
		t.Fatal("lease was transferable to another request")
	}
	for _, bad := range []HistoryView{{}, {Source: bytes.NewReader(nil), Present: true, Size: -1}, {Source: view.Source, Present: true, Size: view.Size, Spans: []jsonshape.Span{{Offset: -1, Length: 1}}}, {Source: view.Source, Present: true, Size: view.Size, Spans: []jsonshape.Span{{Offset: 1, Length: 99}}}} {
		if got, err := l.Verify(t.Context(), input(2), bad); err == nil || got.Items != nil {
			t.Fatal("invalid view exposed content")
		}
	}
	l.Release()
	if raw := l.CopyHistory(t.Context(), input(2)); raw != nil {
		t.Fatal("released lease exposed content")
	}
}
