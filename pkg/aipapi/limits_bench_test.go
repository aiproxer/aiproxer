package aipapi_test

import (
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// benchValidateHistoryCall mirrors the runtime large-history fixture
// (internal/core/runtime BenchmarkExecutorExecuteAndDrain32DeltasLargeHistory):
// a content-realistic agent history whose canonical envelope validation must not
// allocate per part.
func benchValidateHistoryCall(items, partsPerItem int) aipapi.Call {
	its := make([]aipapi.Item, 0, items)
	for range items {
		parts := make([]aipapi.ContentPart, 0, partsPerItem)
		for range partsPerItem {
			parts = append(parts, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "history part with representative payload text"})
		}
		its = append(its, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: parts})
	}
	return aipapi.Call{Route: aipapi.RouteIntent{Selector: "stub:m"}, Items: its}
}

// BenchmarkCallValidate_history measures canonical envelope validation across
// request-history sizes. Diagnostic field labels are rendered only for
// violations, so a valid call must stay flat in part count.
func BenchmarkCallValidate_history(b *testing.B) {
	for _, tc := range []struct {
		items int
		parts int
	}{
		{20, 4},
		{100, 20},
	} {
		call := benchValidateHistoryCall(tc.items, tc.parts)
		b.Run(fmt.Sprintf("items=%d/parts=%d", tc.items, tc.parts), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := call.Validate(); err != nil {
					b.Fatalf("valid call rejected: %v", err)
				}
			}
		})
	}
}
