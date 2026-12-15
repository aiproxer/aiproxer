package frontend

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCallHasPart_OrderedAuthority(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.com/a.png"},
		}}},
	}
	if !callHasPart(call, aipapi.PartImageRef) {
		t.Fatal("ordered image part not observed")
	}
	if callHasPart(call, aipapi.PartFileRef) {
		t.Fatal("absent document part reported present")
	}
}
