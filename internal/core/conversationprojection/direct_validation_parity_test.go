package conversationprojection

import (
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type parityBlobSource struct {
	text              string
	length            int64
	openErr, closeErr bool
}

func (s parityBlobSource) Len() int64       { return s.length }
func (s parityBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s parityBlobSource) Open() (io.ReadCloser, error) {
	if s.openErr {
		return nil, errors.New("parity source open error")
	}
	return parityBlobReader{Reader: strings.NewReader(s.text), closeErr: s.closeErr}, nil
}

type parityBlobReader struct {
	io.Reader
	closeErr bool
}

func (r parityBlobReader) Close() error {
	if r.closeErr {
		return errors.New("parity source close error")
	}
	return nil
}

func parityBlob(t *testing.T, src parityBlobSource) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

// TestDirectValidationParityWithAtomPath pins that the zero-copy direct
// validation reports failure exactly when AtomOf+HashAtom would, across
// every kind, raw-JSON field, and blob slot. The empty-view trajectory and
// the hashed trajectory must never disagree on whether an element is valid.
func TestDirectValidationParityWithAtomPath(t *testing.T) {
	goodBlob := func() *aipapi.ContentBlob { return parityBlob(t, parityBlobSource{text: "blob", length: 4}) }
	badBlob := func() *aipapi.ContentBlob { return parityBlob(t, parityBlobSource{openErr: true}) }
	badJSON := jsoncodec.RawMessage(`{"broken":`)
	goodJSON := jsoncodec.RawMessage(`{"a":1}`)

	reasoningWith := func(mut func(*aipapi.ReasoningPart)) *aipapi.ReasoningPart {
		rp := &aipapi.ReasoningPart{Dialect: "x", Text: "t"}
		mut(rp)
		return rp
	}

	items := []struct {
		name string
		item aipapi.Item
	}{
		{"valid text", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		{"empty content", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser}},
		{"invalid role", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: "bogus", Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		{"variant field", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, ToolCall: &aipapi.ToolCallItem{}, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		{"envelope accepted", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "g", Count: 1}, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		{"json invalid inline", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{"broken":`}}}},
		{"json valid inline", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{"a":1}`}}}},
		{"json invalid annotation", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{}`, Annotation: &aipapi.AnnotationPart{Type: "t", Data: badJSON}}}}},
		{"json blob valid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: parityBlob(t, parityBlobSource{text: `{"b":2}`, length: 7})}}}},
		{"json blob invalid content", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: parityBlob(t, parityBlobSource{text: `not json`, length: 8})}}}},
		{"json blob open error", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: badBlob()}}}},
		{"json invalid inline and bad blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{"broken":`, TextBlob: badBlob()}}}},
		{"text bad blob then json invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: badBlob()}, {Kind: aipapi.ContentPartJSON, Text: `{"broken":`}}}},
		{"text with invalid annotation ignored", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x", Annotation: &aipapi.AnnotationPart{Type: "t", Data: badJSON}}}}},
		{"text with invalid reasoning ignored", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x", Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.Opaque = badJSON })}}}},
		{"image invalid annotation", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "i", Annotation: &aipapi.AnnotationPart{Type: "t", Data: badJSON}}}}},
		{"image valid annotation", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "i", Annotation: &aipapi.AnnotationPart{Type: "t", Data: goodJSON}}}}},
		{"annotation kind invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Type: "t", Data: badJSON}}}}},
		{"annotation kind nil", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartAnnotation}}}},
		{"extension invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "x:y", Data: badJSON}}}}},
		{"extension nil", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartExtension}}}},
		{"extension empty data", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "x:y"}}}}},
		{"reasoning opaque invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.Opaque = badJSON })}}}},
		{"reasoning summary invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.Summary = badJSON })}}}},
		{"reasoning content invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.Content = badJSON })}}}},
		{"reasoning encrypted invalid", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.EncryptedContent = badJSON })}}}},
		{"reasoning valid raws", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) {
			rp.Opaque, rp.Summary, rp.Content, rp.EncryptedContent = goodJSON, goodJSON, goodJSON, goodJSON
		})}}}},
		{"reasoning nil", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning}}}},
		{"file data blob bad", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "f", FileDataBlob: badBlob()}}}},
		{"file data blob good", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "f", FileDataBlob: goodBlob()}}}},
		{"refusal blob bad", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, RefusalBlob: badBlob()}}}},
		{"tool result blob bad", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleTool, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult, TextBlob: badBlob()}}}},
		{"text blob bad", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: badBlob()}}}},
		{"text blob close error", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: parityBlob(t, parityBlobSource{text: "x", length: 1, closeErr: true})}}}},
		{"summary with bad textblob ignored", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartSummary, Summary: "s", TextBlob: badBlob()}}}},
		{"unsupported kind", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartKind("bogus"), Text: "x"}}}},
	}
	for _, tc := range items {
		t.Run("item/"+tc.name, func(t *testing.T) {
			atom, atomErr := AtomOfItem(tc.item)
			var hashedErr error
			if atomErr == nil {
				_, hashedErr = HashAtom(atom)
			} else {
				hashedErr = atomErr
			}
			directErr := validateItemDirect(tc.item)
			if (directErr == nil) != (hashedErr == nil) {
				t.Errorf("presence mismatch: direct=%v hashed=%v (atom err=%v)", directErr, hashedErr, atomErr)
			}
		})
	}

	messages := []struct {
		name string
		msg  aipapi.Message
	}{
		{"valid text", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "hi"}}}},
		{"empty parts", aipapi.Message{Role: aipapi.RoleUser}},
		{"invalid role", aipapi.Message{Role: "bogus", Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "hi"}}}},
		{"json invalid", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: badJSON}}}},
		{"json valid", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: goodJSON}}}},
		{"json empty content", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON}}}},
		{"image invalid content", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartImageRef, ImageRef: "i", Content: badJSON}}}},
		{"image valid content", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartImageRef, ImageRef: "i", Content: goodJSON}}}},
		{"reasoning invalid opaque", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: reasoningWith(func(rp *aipapi.ReasoningPart) { rp.Opaque = badJSON })}}}},
		{"reasoning nil", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning}}}},
		{"text blob bad", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: badBlob()}}}},
		{"refusal blob bad", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, TextBlob: badBlob()}}}},
		{"tool result blob bad", aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", TextBlob: badBlob()}}}},
		{"json part bad textblob ignored", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: goodJSON, TextBlob: badBlob()}}}},
		{"tool result bad contentblob ignored", aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", Text: "out", ContentBlob: badBlob()}}}},
		{"text invalid content ignored", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "x", Content: badJSON}}}},
		{"text bad blob before json invalid", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: badBlob()}, {Kind: aipapi.PartJSON, Content: badJSON}}}},
		{"unsupported kind", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartKind("bogus"), Text: "x"}}}},
	}
	for _, tc := range messages {
		t.Run("message/"+tc.name, func(t *testing.T) {
			atom, atomErr := AtomOfMessage(tc.msg)
			var hashedErr error
			if atomErr == nil {
				_, hashedErr = HashAtom(atom)
			} else {
				hashedErr = atomErr
			}
			directErr := validateMessageDirect(tc.msg)
			if (directErr == nil) != (hashedErr == nil) {
				t.Errorf("presence mismatch: direct=%v hashed=%v (atom err=%v)", directErr, hashedErr, atomErr)
			}
		})
	}
}
