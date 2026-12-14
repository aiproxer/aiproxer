package checkpoint_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBillableLeafMemo_OrderedRegionParity(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{ID: "req-ordered-leaf", Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered body"}},
	}}}
	cold, err := checkpoint.FreezeBillable(call)
	if err != nil {
		t.Fatal(err)
	}
	om := diag.NewOrderedLeafMemo(t.Context(), nil, true)
	bm := checkpoint.NewBillableLeafMemo(t.Context(), nil, true).WithOrderedMemo(om)
	got, err := checkpoint.FreezeBillableWithMemo(call, bm)
	if err != nil {
		t.Fatal(err)
	}
	if got.Fingerprint != cold.Fingerprint {
		t.Fatalf("ordered collect freeze differs from cold")
	}
	if len(om.DerivedItems()) == 0 {
		t.Fatal("ordered memo collected no leaves")
	}
}
