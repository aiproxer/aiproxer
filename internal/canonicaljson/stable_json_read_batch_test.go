package canonicaljson_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSumCallBatchesOrderedBlobReads(t *testing.T) {
	prose := "A representative prompt includes paths, instructions and examples. Quote: \"check this\", 日本語, 🚀.\n"
	text := strings.Repeat(prose, (1<<20)/len(prose))
	src := &countingSource{data: text}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}}}
	want, ok := canonicaljson.SumCall(call, true)
	if !ok {
		t.Fatal("inline content could not be hashed")
	}
	call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	got, ok := canonicaljson.SumCall(call, true)
	if !ok || got != want {
		t.Fatalf("spilled fingerprint mismatch: got %x, want %x, ok=%t", got, want, ok)
	}
	if src.Opens != 1 || src.Bytes != int64(len(text)) || src.Reads > 64 {
		t.Fatalf("expected a single batched scan of %d payload bytes, got opens=%d bytes=%d reads=%d", len(text), src.Opens, src.Bytes, src.Reads)
	}
}
