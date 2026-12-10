package conversationprojection_test

import (
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestProjectedRawResultIdentityMatchesInlineOrderedBaseline(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	raw := " \t{\"x\":\"" + strings.Repeat("雪", 24000) + "\\u003c\"}\r\n"
	source, err := session.Store(strings.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	var calls []aipapi.Call
	for _, spilled := range []bool{false, true} {
		p := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "work", Content: json.RawMessage(raw)}
		if spilled {
			p.Content, p.ContentBlob = nil, blob
		}
		c, err := aipapi.AdaptCallForCandidate(aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}}}},
			aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	for _, metering := range []bool{false, true} {
		want, ok := canonicaljson.SumCall(&calls[0], metering)
		if !ok {
			t.Fatal("inline baseline cannot be fingerprinted")
		}
		got, ok := canonicaljson.SumCall(&calls[1], metering)
		if !ok || got != want {
			t.Fatalf("same-shape canonical fingerprint differs (metering=%t)", metering)
		}
	}
	materialized, err := aipapi.MaterializeBlobs(calls[1])
	if err != nil {
		t.Fatal(err)
	}
	a, err := json.Marshal(calls[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(materialized)
	if err != nil || string(a) != string(b) {
		t.Fatalf("logical canonical bytes differ: %v", err)
	}
}

func TestSpilledTextIdentityBoundedAllocation(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("a", 32767) + "\r\n" + strings.Repeat("b", 32765) + "\u2028\u2029<>&\x00\t\\\"\xff" + strings.Repeat("z", 4<<20)
	source, err := session.Store(strings.NewReader(text), int64(len(text)))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	item := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}, {Kind: aipapi.ContentPartText, Text: ""}, {Kind: aipapi.ContentPartImageRef, ImageRef: "image"}, {Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "thinking"}}}}
	inline := aipapi.CloneCall(aipapi.Call{Items: []aipapi.Item{item}}).Items[0]
	inline.Content[0].TextBlob, inline.Content[0].Text = nil, text
	atom, err := conversationprojection.AtomOfItem(inline)
	if err != nil {
		t.Fatal(err)
	}
	want, err := conversationprojection.HashAtom(atom)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := conversationprojection.ItemIdentityOf(item)
	runtime.ReadMemStats(&after)
	if err != nil || got != want {
		t.Fatalf("streamed identity = %q, %v; want %q", got, err, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("identity allocated %d bytes for %d-byte spilled text", allocated, len(text))
	}
	msg := aipapi.Message{Role: item.Role, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}, {Kind: aipapi.PartText}, {Kind: aipapi.PartImageRef, ImageRef: "image"}, {Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "thinking"}}}}
	runtime.ReadMemStats(&before)
	got, err = conversationprojection.MessageIdentityOf(msg)
	runtime.ReadMemStats(&after)
	if err != nil || got != want {
		t.Fatalf("legacy identity = %q, %v; want %q", got, err, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("legacy identity allocated %d bytes for %d-byte spilled text", allocated, len(text))
	}
}

func TestSpilledJSONIdentityBoundedAllocation(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("a", 4<<20) + `<>&\n\u2028\ud83d\ude00`
	raw := ` {"z":"` + text + `","a":[2, {"b":false,"a":null}],"z2":1e+02,"dup":"old","dup":"new"}`
	source, err := session.Store(strings.NewReader(raw), int64(len(raw)))
	if err != nil || source == nil {
		t.Fatalf("spill source present=%v: %v", source != nil, err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	annotation := &aipapi.AnnotationPart{Type: "fixture", Data: json.RawMessage(`{"json":0,"text":"x"}`)}
	inline := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: raw, Annotation: annotation}}}
	want, err := conversationprojection.ItemIdentityOf(inline)
	if err != nil {
		t.Fatal(err)
	}
	spilled := inline
	spilled.Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: blob, Annotation: annotation}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := conversationprojection.ItemIdentityOf(spilled)
	runtime.ReadMemStats(&after)
	if err != nil || got != want {
		t.Fatalf("streamed JSON identity = %q, %v; want %q", got, err, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("identity allocated %d bytes for %d-byte spilled JSON", allocated, len(raw))
	}
}

// TestSpilledTokenHeavyJSONIdentityBoundedAllocation pins the R3.3 bound at the
// identity boundary: a token-per-node plan allocated 12.5 MB for this document.
func TestSpilledTokenHeavyJSONIdentityBoundedAllocation(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	raw := "[" + strings.TrimSuffix(strings.Repeat("1,", 100_000), ",") + "]"
	source, err := session.Store(strings.NewReader(raw), int64(len(raw)))
	if err != nil || source == nil {
		t.Fatalf("spill source present=%v: %v", source != nil, err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	annotation := &aipapi.AnnotationPart{Type: "fixture", Data: json.RawMessage(`{"json":0,"text":"x"}`)}
	inline := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: raw, Annotation: annotation}}}
	want, err := conversationprojection.ItemIdentityOf(inline)
	if err != nil {
		t.Fatal(err)
	}
	spilled := inline
	spilled.Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: blob, Annotation: annotation}}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err := conversationprojection.ItemIdentityOf(spilled)
	runtime.ReadMemStats(&after)
	if err != nil || got != want {
		t.Fatalf("streamed JSON identity = %q, %v; want %q", got, err, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 256<<10 {
		t.Fatalf("identity allocated %d bytes for %d-byte spilled JSON", allocated, len(raw))
	}
}

type identityBlobSource struct {
	text              string
	length            int64
	openErr, closeErr bool
}

func (s identityBlobSource) Len() int64       { return s.length }
func (s identityBlobSource) SHA256() [32]byte { return [32]byte{} }
func (s identityBlobSource) Open() (io.ReadCloser, error) {
	if s.openErr {
		return nil, errors.New("private source error")
	}
	return identityBlobReader{Reader: strings.NewReader(s.text), closeErr: s.closeErr}, nil
}

type identityBlobReader struct {
	io.Reader
	closeErr bool
}

func (r identityBlobReader) Close() error {
	if r.closeErr {
		return errors.New("private source error")
	}
	return nil
}

func TestSpilledTextIdentityDifferential(t *testing.T) {
	for _, text := range []string{"", "\r", "\r\r\n", "\n", "a\x00\xff\u2028\u2029<>&\\\"", strings.Repeat("x", 32767) + "\r\n", strings.Repeat("x", 32767) + "\xe2\u2028", strings.Repeat("x", 32766) + "\U0001f600", strings.Repeat("x", 32767) + "\xe2\r\n"} {
		blob, err := aipapi.NewContentBlob(identityBlobSource{text: text, length: int64(len(text))})
		if err != nil {
			t.Fatal(err)
		}
		item := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: " user ", Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline\r"}, {Kind: aipapi.ContentPartText, Text: "ignored", TextBlob: blob}, {Kind: aipapi.ContentPartText, TextBlob: blob}}}
		inline := aipapi.CloneCall(aipapi.Call{Items: []aipapi.Item{item}}).Items[0]
		for i := 1; i < len(inline.Content); i++ {
			inline.Content[i].TextBlob, inline.Content[i].Text = nil, text
		}
		atom, err := conversationprojection.AtomOfItem(inline)
		if err != nil {
			t.Fatal(err)
		}
		want, err := conversationprojection.HashAtom(atom)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := conversationprojection.ItemIdentityOf(item); err != nil || got != want {
			t.Fatalf("len %d: got %q, %v; want %q", len(text), got, err, want)
		}
	}
	for _, source := range []identityBlobSource{{text: "x", length: 2}, {text: "xx", length: 1}, {text: "x", length: 0}, {openErr: true}, {text: "x", length: 1, closeErr: true}, {closeErr: true}} {
		blob, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		item := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}
		if got, err := conversationprojection.ItemIdentityOf(item); got != "" || err != aipapi.ErrContentBlobRead {
			t.Fatalf("read error = %q, %v", got, err)
		}
	}
}

func TestCanonicalAtomSerializationMatchesV1JSON(t *testing.T) {
	type originalV1 conversationprojection.MessageAtomV1
	for _, content := range [][]conversationprojection.NormalizedContent{
		nil,
		{},
		{
			{Kind: conversationprojection.ContentKindText, Text: "x<&\u2028"},
			{Kind: conversationprojection.ContentKindFileRef, FileData: "a\r\nb", FileName: "fixture"},
			{Kind: conversationprojection.ContentKindRefusal, Refusal: "r<&", ChatRefusalContent: aipapi.ChatRefusalContentArray},
			{Kind: conversationprojection.ContentKindReasoning, Reasoning: &conversationprojection.NormalizedReasoning{
				Dialect:                 "anthropic",
				Text:                    "t<&",
				Signature:               "sig",
				Opaque:                  json.RawMessage(`{ "b" : 2, "a" : "<&>" }`),
				Summary:                 json.RawMessage(`[ 1, 2 ]`),
				Content:                 json.RawMessage(`{"z":null}`),
				EncryptedContent:        json.RawMessage(`"opaque\u2028"`),
				EncryptedContentPresent: true,
			}},
			{Kind: conversationprojection.ContentKindAnnotation, Annotation: &conversationprojection.NormalizedAnnotation{Type: "a", Data: json.RawMessage(`{ "z" : 1 }`)}},
			{Kind: conversationprojection.ContentKindExtension, Extension: &conversationprojection.NormalizedExtension{Namespace: "n", Type: "t", Implementor: "i", Data: json.RawMessage(`{ "q" : "<&>" }`)}},
			{Kind: conversationprojection.ContentKindJSON, JSON: json.RawMessage(`{ "k" : [ 1, 2 ] }`)},
		},
	} {
		atom := conversationprojection.MessageAtomV1{Role: aipapi.RoleUser, Content: content}
		want, err := json.Marshal(originalV1(atom))
		if err != nil {
			t.Fatal(err)
		}
		got, err := conversationprojection.CanonicalAtomBytes(atom)
		if err != nil || string(got) != string(want) {
			t.Fatalf("identity bytes = %q, %v; want %q", got, err, want)
		}
	}
}

func TestPersistedIdentityMatchesNormalizedSpill(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(s string) *aipapi.ContentBlob {
		t.Helper()
		source, err := session.Store(strings.NewReader(s), int64(len(s)))
		if err != nil {
			t.Fatal(err)
		}
		b, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	padding := strings.Repeat("a", spill.Threshold)
	text := store(padding + "\r\nnew\rrun")
	inline := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(padding + "\nnew\nrun")}}
	msg := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: text}}}
	want, err := conversationprojection.MessageIdentityOf(inline)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := conversationprojection.MessageIdentityOf(msg); err != nil || got != want {
		t.Fatalf("spilled CRLF message identity = %s, %v; want %s", got, err, want)
	}
	item := func(part aipapi.ContentPart) (conversationprojection.MessageIdentity, error) {
		return conversationprojection.ItemIdentityOf(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}})
	}
	for _, tc := range []struct{ inline, spilled aipapi.ContentPart }{
		{aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: `{"a":1,"z":"` + padding + `"}`}, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: store(` { "z": "` + padding + `", "a": 1 }`)}},
		{aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: padding + "\nreason"}, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, RefusalBlob: store(padding + "\r\nreason")}},
		{aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileMIME: "text/plain", FileName: "file", FileData: padding + "\r\n<é>"}, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "ref", FileMIME: "text/plain", FileName: "file", FileDataBlob: store(padding + "\r\n<é>")}},
	} {
		want, err := item(tc.inline)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := item(tc.spilled); err != nil || got != want {
			t.Fatalf("%s spill identity = %s, %v; want %s", tc.inline.Kind, got, err, want)
		}
	}
	session.Close()
	if got, err := conversationprojection.MessageIdentityOf(msg); got != "" || !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("expired spill identity = %q, %v", got, err)
	}
}
