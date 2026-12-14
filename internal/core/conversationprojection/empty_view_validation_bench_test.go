package conversationprojection_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkEmptyViewValidation(b *testing.B) {
	b.Run("ordered", func(b *testing.B) {
		for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
			b.Run(fmt.Sprintf("inline/%dKiB", size>>10), func(b *testing.B) {
				benchEmptyViewValidation(b, validationTextCall(strings.Repeat("x", size)), conversationprojection.Snapshot{})
			})
		}
		for _, offset := range []int{0, 1 << 19, (1 << 20) - 32} {
			b.Run(fmt.Sprintf("escaped/%d", offset), func(b *testing.B) {
				text := strings.Repeat("x", offset) + "\r\n\t<>&\x00\xff\u2028\\\"😀" + strings.Repeat("y", (1<<20)-offset-32)
				benchEmptyViewValidation(b, validationTextCall(text), conversationprojection.Snapshot{})
			})
		}
		b.Run("small", func(b *testing.B) {
			benchEmptyViewValidation(b, validationTextCall("hello"), conversationprojection.Snapshot{})
		})
		b.Run("many-small-parts", func(b *testing.B) {
			texts := make([]string, 256)
			for i := range texts {
				texts[i] = "hello\n\"世界\""
			}
			benchEmptyViewValidation(b, validationTextCall(texts...), conversationprojection.Snapshot{})
		})
		b.Run("mixed", func(b *testing.B) {
			log := strings.Repeat("[INFO] entry=\"ok\" 200 0.123s\n", 1024)
			code := strings.Repeat("func f() { return \"<hello>\" }\n", 1024)
			raw := `{"result":[1,2,3],"meta":null}`
			call := validationTextCall("hello", code, log)
			call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: raw})
			benchEmptyViewValidation(b, call, conversationprojection.Snapshot{})
		})
		b.Run("encrypted-blob", func(b *testing.B) {
			text := strings.Repeat("x", 1<<20)
			session := spill.NewSession(spill.NewLedger(), nil)
			b.Cleanup(session.Close)
			source, err := session.Store(strings.NewReader(text), int64(len(text)))
			if err != nil || source == nil {
				b.Fatalf("store: %v, source present: %v", err, source != nil)
			}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				b.Fatal(err)
			}
			call := validationTextCall(text)
			call.Items[0].Content[0].Text, call.Items[0].Content[0].TextBlob = "", blob
			benchEmptyViewValidation(b, call, conversationprojection.Snapshot{})
		})
		b.Run("nonempty-control", func(b *testing.B) {
			benchEmptyViewValidation(b, validationTextCall(strings.Repeat("x", 1<<20)), conversationprojection.Snapshot{NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()}})
		})
	})
}

func validationTextCall(texts ...string) aipapi.Call {
	parts := make([]aipapi.ContentPart, len(texts))
	for i, text := range texts {
		parts[i] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
	}
	return orderedPartCall(parts...)
}

func benchEmptyViewValidation(b *testing.B, call aipapi.Call, snap conversationprojection.Snapshot) {
	if err := call.Validate(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := conversationprojection.FilterNeverBackend(call, snap)
		if err != nil {
			b.Fatal(err)
		}
		if len(out.Items) != len(call.Items) {
			b.Fatal("projection lost messages")
		}
	}
}
