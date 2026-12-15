package proxymemory

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered"}}}}}
	if got := RenderHistory(call); len(got) != 1 || got[0].Text != "ordered" {
		t.Fatalf("ordered transcript missed: %+v", got)
	}
	empty := &aipapi.Call{}
	injectMemory(empty, "memory")
	if len(empty.Items) != 1 || empty.Instructions != nil {
		t.Fatalf("memory not injected into Items: %+v", empty)
	}
}
