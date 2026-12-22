package chatreasoning_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
)

var benchSink aipapi.Call

func benchBridgeCall() aipapi.Call {
	items := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:           "plan",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
		}}},
	}
	for i := 0; i < 100; i++ {
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "mx", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("x", 200)}}})
	}
	call := aipapi.Call{Items: items}
	params := jsoncodec.RawMessage(`{"type":"object","properties":{"` + strings.Repeat("p", 2048) + `":{"type":"string"}}}`)
	for i := 0; i < 20; i++ {
		call.Tools = append(call.Tools, aipapi.ToolDef{Name: "tool", Parameters: params})
	}
	return call
}

func benchManyPartsCall() aipapi.Call {
	items := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
	}
	for i := 0; i < 50; i++ {
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindReasoning, ID: "rs", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:           "plan",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
			Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"plan"}]`),
			ContentPresent: true,
		}}})
	}
	return aipapi.Call{Items: items}
}

func BenchmarkBridgeReasoningCallToChatManyParts(b *testing.B) {
	call := benchManyPartsCall()
	b.ReportAllocs()
	for b.Loop() {
		out, err := chatreasoning.BridgeReasoningCallToChat(call)
		if err != nil {
			b.Fatal(err)
		}
		benchSink = out
	}
}

func BenchmarkBridgeReasoningCallToChat(b *testing.B) {
	call := benchBridgeCall()
	b.ReportAllocs()
	for b.Loop() {
		out, err := chatreasoning.BridgeReasoningCallToChat(call)
		if err != nil {
			b.Fatal(err)
		}
		benchSink = out
	}
}
