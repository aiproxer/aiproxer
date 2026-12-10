package checkpoint_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBillableV2VerifiedSpillParityAndWidening(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	defer session.Close()
	text := strings.Repeat("fixture <&>\n\u2028 ", 12<<10)
	store := func(text string) *aipapi.ContentBlob {
		t.Helper()
		source, err := session.Store(strings.NewReader(text), int64(len(text)))
		if err != nil || source == nil {
			t.Fatalf("store: %v", err)
		}
		blob, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	original, changed := store(text), store("X"+text[1:])
	for _, makeCall := range []struct {
		name string
		call func(string, *aipapi.ContentBlob) aipapi.Call
	}{
		{name: "legacy", call: func(text string, b *aipapi.ContentBlob) aipapi.Call {
			return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text, TextBlob: b}}}}}
		}},
		{name: "ordered", call: func(text string, b *aipapi.ContentBlob) aipapi.Call {
			return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text, TextBlob: b}}}}}
		}},
		{name: "ordered refusal", call: func(text string, b *aipapi.ContentBlob) aipapi.Call {
			return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: text, RefusalBlob: b}}}}}
		}},
		{name: "ordered file", call: func(text string, b *aipapi.ContentBlob) aipapi.Call {
			return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileData: text, FileDataBlob: b}}}}}
		}},
		{name: "ordered tool output", call: func(text string, b *aipapi.ContentBlob) aipapi.Call {
			return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{Output: text, OutputBlob: b}}}}
		}},
	} {
		t.Run(makeCall.name, func(t *testing.T) {
			inline := makeCall.call(text, nil)
			spilled := makeCall.call("", original)
			inline.Options.MaxOutputTokens = new(100)
			spilled.Options.MaxOutputTokens = new(80)
			f, err := checkpoint.FreezeBillable(inline)
			if err != nil {
				t.Fatal(err)
			}
			next, err := f.CheckNotWidened(spilled)
			if err != nil || next.Fingerprint != f.Fingerprint {
				t.Fatalf("inline/spill mismatch: %v", err)
			}
			rewritten := makeCall.call("", changed)
			rewritten.Options.MaxOutputTokens = new(80)
			if err := next.AssertNotWidened(rewritten); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
				t.Fatalf("same-size content substitution accepted: %v", err)
			}
			if err := next.AssertNotWidened(inline); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
				t.Fatalf("raised bound accepted: %v", err)
			}
		})
	}
	// Structured output keeps its existing representation rules rather than
	// treating arbitrary JSON as a spillable string.
	raw := `["` + strings.Repeat("a", 128<<10) + `"]`
	rawBlob := store(raw)
	for _, pair := range []struct{ inline, spilled aipapi.Call }{
		{
			inline:  aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, Content: []byte(raw)}}}}},
			spilled: aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ContentBlob: rawBlob}}}}},
		},
		{
			inline:  aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutput: []byte(raw)}}}},
			spilled: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: rawBlob}}}},
		},
	} {
		if err := checkpoint.AssertNotWidened(pair.inline, pair.spilled); err != nil {
			t.Fatalf("structured output representation changed fingerprint: %v", err)
		}
	}
	session.Close()
	if _, err := checkpoint.FreezeBillable(aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: original}}}}}); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("expired verified source accepted: %v", err)
	}
}
