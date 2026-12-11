package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func recvTurnFactsBenchCall() aipapi.Call {
	parts := make([]aipapi.ContentPart, 20)
	for i := range parts {
		parts[i] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "history part with representative payload text"}
	}
	items := make([]aipapi.Item, 100)
	for i := range items {
		items[i] = aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: parts}
	}
	return aipapi.Call{Route: aipapi.RouteIntent{Selector: "stub:m"}, Items: items}
}

// BenchmarkRequestTerminalFactsToRecvTurnFactsLargeHistory proves the conversion
// copies each immutable call once instead of once in the caller and again in
// newRecvTurnFacts.
func BenchmarkRequestTerminalFactsToRecvTurnFactsLargeHistory(b *testing.B) {
	call := recvTurnFactsBenchCall()
	facts := requestTerminalFacts{call: call, ingressCall: call, conversationFilteredBaseline: call}
	b.ReportAllocs()
	for b.Loop() {
		got := facts.toRecvTurnFacts(context.Background())
		if len(got.baseline.Items) != 100 || len(got.ingressCall.Items) != 100 || len(got.conversationFilteredBaseline.Items) != 100 {
			b.Fatal("terminal facts lost the large history")
		}
	}
}
