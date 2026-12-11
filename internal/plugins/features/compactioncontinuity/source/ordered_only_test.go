package source

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	legacy := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("remember this decision")}}}}
	out, err := Prepare(context.Background(), Input{Call: legacy})
	if err != nil {
		t.Fatal(err)
	}
	if out.HighWatermark.ItemCount != 0 || len(out.NewEntries) != 0 {
		t.Fatalf("legacy history consumed: %+v", out)
	}
	legacy.Items = []aipapi.Item{textItem("u", aipapi.RoleUser, "remember this decision")}
	out, err = Prepare(context.Background(), Input{Call: legacy})
	if err != nil || out.HighWatermark.ItemCount != 1 || len(out.NewEntries) != 1 {
		t.Fatalf("ordered history missing: %+v %v", out, err)
	}
}
