package backendplugin_test

import (
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func BenchmarkCallFromInvocation_items(b *testing.B) {
	text := "history part with representative payload text"
	parts := func() []backendplugin.InvocationContentPart {
		return []backendplugin.InvocationContentPart{
			{Kind: backendplugin.PartKindText, Text: &text},
			{Kind: backendplugin.PartKindText, Text: &text},
		}
	}
	items := make([]backendplugin.InvocationItem, 0, 300)
	for i := range 300 {
		items = append(items, backendplugin.InvocationItem{
			Kind: "message", ID: fmt.Sprint(i), Status: string(aipapi.ItemStatusCompleted), Role: backendplugin.RoleUser,
			Content: parts(),
		})
	}
	inv := backendplugin.Invocation{
		RequestID: "r", AttemptID: "a", ALegID: "aleg", BLegID: "bleg",
		CanonicalModelID: "m",
		Items:            items,
		Options:          backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
	if _, err := backendplugin.CallFromInvocation(inv); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		call, err := backendplugin.CallFromInvocation(inv)
		if err != nil {
			b.Fatal(err)
		}
		_ = call
	}
}

func BenchmarkCallFromInvocation_reasoningRawJSON(b *testing.B) {
	inv := rawJSONRichInvocation()
	if _, err := backendplugin.CallFromInvocation(inv); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		call, err := backendplugin.CallFromInvocation(inv)
		if err != nil {
			b.Fatal(err)
		}
		_ = call
	}
}
