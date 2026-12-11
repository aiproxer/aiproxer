package refparts

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	h := NewRequestPartHook(Config{Suffix: " suffix"})
	run := func(call *aipapi.Call) error { return h.HandleRequestParts(t.Context(), call, sdk.PartMeta{}) }
	for _, spilled := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "spilled"}[spilled], func(t *testing.T) {
			part := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "hi"}
			if spilled {
				part.TextBlob, _ = blobfixture.New(t, "hi")
				part.Text = ""
			}
			original := part.TextBlob
			call := &aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "untouched"}}},
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}, part, {Kind: aipapi.ContentPartText, Text: "later"}}},
			}}
			if err := run(call); err != nil {
				t.Fatal(err)
			}
			got := call.Items[1].Content[1]
			if got.Text != "hi suffix" || got.TextBlob != nil || call.Messages != nil || call.Items[0].Content[0].Text != "untouched" || call.Items[1].Content[2].Text != "later" {
				t.Fatalf("ordered mutation missing or too broad: %+v", call)
			}
			if original != nil {
				text, err := blobread.ReadText(original, 1024)
				if err != nil || text != "hi" {
					t.Fatalf("borrowed blob changed: %q %v", text, err)
				}
			}
		})
	}
	blob, closeBlob := blobfixture.New(t, "hi")
	closeBlob()
	call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	if err := run(call); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("unreadable selected text: %v", err)
	}
	if call.Items[0].Content[0].TextBlob != blob || call.Items[0].Content[0].Text != "" {
		t.Fatal("failed read changed the original part")
	}
	legacy := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("legacy")}}}}
	if err := run(legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Messages[0].Parts[0].Text != "legacy" || legacy.Items != nil {
		t.Fatal("legacy mutation remains active")
	}
}
