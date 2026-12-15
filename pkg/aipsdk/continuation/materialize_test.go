package continuation_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestMaterializers_RetainOnlyActiveInstructionEnvelope(t *testing.T) {
	t.Parallel()
	store, scope, id := provenanceFixture(t)
	base := aipapi.Call{
		PreviousResponseID: id.String(),
		Instructions:       []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("  active directive\n")}}},
		Items:              []aipapi.Item{provenanceItem("second", aipapi.RoleUser)},
	}
	want := []aipapi.Item{provenanceItem("first", aipapi.RoleUser), provenanceItem("answer", aipapi.RoleAssistant), provenanceItem("second", aipapi.RoleUser)}
	for _, resolver := range []bool{false, true} {
		var out aipapi.Call
		var err error
		if resolver {
			out, _, err = aipcont.NewResolver(store, aipcont.Bounds{}).ResolveParent(context.Background(), scope, id.String(), base)
		} else {
			out, _, err = aipcont.MaterializeCall(context.Background(), aipcont.MaterializeInput{Store: store, Scope: scope, StartID: id, NewInput: base.Items}, base)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.Instructions, base.Instructions) || !reflect.DeepEqual(out.Items, want) || !out.HasItemAuthority() {
			t.Fatalf("resolver=%v: instruction/history separation lost: %#v", resolver, out)
		}
		out.Instructions[0].Parts[0].Text = "mutated output"
		if base.Instructions[0].Parts[0].Text != "  active directive\n" {
			t.Fatal("materialized output aliases active request instructions")
		}
		record, err := store.Get(context.Background(), scope, id)
		if err != nil || len(record.InputItems) != 1 || record.InputItems[0].Content[0].Text != "first" {
			t.Fatalf("active instruction contaminated stored history: %#v/%v", record, err)
		}
	}
}
