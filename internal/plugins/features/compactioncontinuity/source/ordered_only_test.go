package source

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{textItem("u", aipapi.RoleUser, "remember this decision")}}
	out, err := Prepare(context.Background(), Input{Call: call})
	if err != nil || out.HighWatermark.ItemCount != 1 || len(out.NewEntries) != 1 {
		t.Fatalf("ordered history missing: %+v %v", out, err)
	}
}
