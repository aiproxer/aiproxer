package editprecision

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	d := mustDetector(t, DefaultLimits())
	call := aipapi.Call{Items: []aipapi.Item{itemToolResult("c", "edit", "No sufficiently similar match found")}}
	if got := d.Detect(call); got.PatternID != SignatureRooFuzzyMatchMissing {
		t.Fatalf("ordered history missed: %+v", got)
	}
}
