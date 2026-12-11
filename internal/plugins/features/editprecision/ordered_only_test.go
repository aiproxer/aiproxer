package editprecision

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	d := mustDetector(t, DefaultLimits())
	call := aipapi.Call{Messages: []aipapi.Message{toolMessage("c", "edit", "No sufficiently similar match found")}}
	if got := d.Detect(call); got.PatternID != "" {
		t.Fatalf("legacy history consumed: %+v", got)
	}
	call.Items = []aipapi.Item{itemToolResult("c", "edit", "No sufficiently similar match found")}
	if got := d.Detect(call); got.PatternID != SignatureRooFuzzyMatchMissing {
		t.Fatalf("ordered history missed: %+v", got)
	}
}
