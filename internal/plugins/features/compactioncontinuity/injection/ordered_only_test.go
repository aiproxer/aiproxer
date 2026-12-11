package injection

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	e := testCapsule(t)
	call := aipapi.Call{PreviousResponseID: "parent", Items: []aipapi.Item{}, Instructions: []aipapi.Message{}}
	out, err := Inject(Input{Call: call, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Call.Items) != 1 || out.Call.Messages != nil || out.Call.Instructions == nil || !HasProjection(out.Call, e, e.BranchBinding, ProjectionLimits{}) {
		t.Fatalf("continuation projection missing: %+v", out)
	}
	legacy := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("legacy")}}}}
	out, err = Inject(Input{Call: legacy, Capsule: e, ExpectedBranchBinding: e.BranchBinding, BoundaryKey: "b"})
	if err == nil || out.Applied || !reflect.DeepEqual(out.Call, legacy) {
		t.Fatalf("legacy input falsely reported applied: %+v %v", out, err)
	}
}
