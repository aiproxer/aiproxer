package canonicaljson_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ValidateMeteringCall must accept exactly the ordered content that
// SumCall(call, true) can canonicalize: same shape grammar, same blob reads.
func TestValidateMeteringCallMatchesSumCallAcceptance(t *testing.T) {
	t.Parallel()
	validBlob := func(text string) *aipapi.ContentBlob {
		blob, err := aipapi.NewContentBlob(&countingSource{data: text})
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	ordered := func(item aipapi.Item) *aipapi.Call {
		return &aipapi.Call{Items: []aipapi.Item{item}}
	}
	customResult := func(output json.RawMessage, blob *aipapi.ContentBlob) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "call_1", Name: "sample_tool", CustomOutput: output, CustomOutputBlob: blob,
		}}
	}
	cases := []struct {
		name string
		call *aipapi.Call
	}{
		{"message text", ordered(aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered history"}},
		})},
		{"custom output string", ordered(customResult(json.RawMessage(`"ok"`), nil))},
		{"custom output array", ordered(customResult(json.RawMessage(`[{"b":1,"a":null}]`), nil))},
		{"custom output padding", ordered(customResult(json.RawMessage("\u00a0\"ok\"\u00a0"), nil))},
		{"custom output blob", ordered(customResult(nil, validBlob(`["structured"]`)))},
		{"custom output empty blob", ordered(customResult(nil, validBlob("")))},
		{"malformed custom output", ordered(customResult(json.RawMessage(`{"unterminated"`), nil))},
		{"malformed custom output blob", ordered(customResult(nil, validBlob(`"unterminated`)))},
		{"custom output wrong root", ordered(customResult(json.RawMessage(`{"ok":true}`), nil))},
		{"opaque reasoning", ordered(aipapi.Item{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{
			Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, EncryptedContent: json.RawMessage("\xff")},
		}})},
		{"invalid blob slot", ordered(aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, FileDataBlob: validBlob("file")}},
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sumOK := canonicaljson.SumCall(tc.call, true)
			validateOK := canonicaljson.ValidateMeteringCall(tc.call)
			if validateOK != sumOK {
				t.Fatalf("ValidateMeteringCall=%t, SumCall=%t", validateOK, sumOK)
			}
		})
	}
}
