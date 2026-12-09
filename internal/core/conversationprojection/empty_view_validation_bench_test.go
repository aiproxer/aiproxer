package conversationprojection_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func BenchmarkEmptyViewValidation(b *testing.B) {
	for _, ordered := range []bool{false, true} {
		name := "legacy"
		if ordered {
			name = "ordered"
		}
		b.Run(name, func(b *testing.B) {
			for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
				b.Run(fmt.Sprintf("inline/%dKiB", size>>10), func(b *testing.B) {
					benchEmptyViewValidation(b, validationTextCall(ordered, strings.Repeat("x", size)), conversationprojection.Snapshot{})
				})
			}
			for _, offset := range []int{0, 1 << 19, (1 << 20) - 32} {
				b.Run(fmt.Sprintf("escaped/%d", offset), func(b *testing.B) {
					text := strings.Repeat("x", offset) + "\r\n\t<>&\x00\xff\u2028\\\"😀" + strings.Repeat("y", (1<<20)-offset-32)
					benchEmptyViewValidation(b, validationTextCall(ordered, text), conversationprojection.Snapshot{})
				})
			}
			b.Run("small", func(b *testing.B) {
				benchEmptyViewValidation(b, validationTextCall(ordered, "hello"), conversationprojection.Snapshot{})
			})
			b.Run("many-small-parts", func(b *testing.B) {
				texts := make([]string, 256)
				for i := range texts {
					texts[i] = "hello\n\"世界\""
				}
				benchEmptyViewValidation(b, validationTextCall(ordered, texts...), conversationprojection.Snapshot{})
			})
			b.Run("mixed", func(b *testing.B) {
				log := strings.Repeat("[INFO] entry=\"ok\" 200 0.123s\n", 1024)
				code := strings.Repeat("func f() { return \"<hello>\" }\n", 1024)
				raw := `{"result":[1,2,3],"meta":null}`
				call := validationTextCall(ordered, "hello", code, log)
				if ordered {
					call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: raw})
				} else {
					call.Messages[0].Parts = append(call.Messages[0].Parts, aipapi.Part{Kind: aipapi.PartJSON, Content: json.RawMessage(raw)})
				}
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
				call := validationTextCall(ordered, text)
				if ordered {
					call.Items[0].Content[0].Text, call.Items[0].Content[0].TextBlob = "", blob
				} else {
					call.Messages[0].Parts[0].Text, call.Messages[0].Parts[0].TextBlob = "", blob
				}
				benchEmptyViewValidation(b, call, conversationprojection.Snapshot{})
			})
			b.Run("nonempty-control", func(b *testing.B) {
				benchEmptyViewValidation(b, validationTextCall(ordered, strings.Repeat("x", 1<<20)), conversationprojection.Snapshot{NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()}})
			})
		})
	}
}

func validationTextCall(ordered bool, texts ...string) aipapi.Call {
	if ordered {
		parts := make([]aipapi.ContentPart, len(texts))
		for i, text := range texts {
			parts[i] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
		}
		return orderedPartCall(parts...)
	}
	parts := make([]aipapi.Part, len(texts))
	for i, text := range texts {
		parts[i] = aipapi.TextPart(text)
	}
	return legacyPartCall(parts...)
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
		if len(out.Items) != len(call.Items) || len(out.Messages) != len(call.Messages) {
			b.Fatal("projection lost messages")
		}
	}
}
