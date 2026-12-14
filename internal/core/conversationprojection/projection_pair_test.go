package conversationprojection_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	cp "github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestProjectWithFilteredBaseline_ParityAndOwnership(t *testing.T) {
	for _, authority := range []string{"enveloped", "item"} {
		t.Run(authority, func(t *testing.T) {
			benchMsgs := []aipapi.Message{textMessage(aipapi.RoleUser, "bench-msg-0"), textMessage(aipapi.RoleUser, "bench-msg-1")}
			var call aipapi.Call
			var excluded cp.MessageIdentity
			var err error
			if authority == "item" {
				call = benchCallWithItems(2)
				excluded, err = cp.ItemIdentityOf(call.Items[1])
				for _, id := range []string{"id-1", "id-0"} {
					call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindItemReference, ID: "ref-" + id, Status: aipapi.ItemStatusCompleted, Reference: &aipapi.ItemReference{ID: id}})
				}
			} else {
				excluded, err = cp.MessageIdentityOf(benchMsgs[1])
				if err != nil {
					t.Fatal(err)
				}
				call = itemsCallFromMessages(nil, benchMsgs...)
			}
			if err != nil {
				t.Fatal(err)
			}
			call.Extensions = make(map[string]json.RawMessage)
			snap := benchSnapshot64Overlays256KiB()
			snap.Steering = snap.Steering[:1]
			snap.NeverBackend = []cp.Tag{{Identity: excluded}}
			want, wantEvidence, err := cp.Project(call, snap)
			if err != nil {
				t.Fatal(err)
			}
			wantBaseline, err := cp.FilterNeverBackend(call, snap)
			if err != nil {
				t.Fatal(err)
			}
			got, evidence, baseline, baselineErr, err := cp.ProjectWithFilteredBaseline(call, snap)
			if err != nil || baselineErr != nil {
				t.Fatalf("pair failed: projected=%v baseline=%v", err, baselineErr)
			}
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(baseline, wantBaseline) || !reflect.DeepEqual(evidence, wantEvidence) {
				t.Fatal("pair changed values, presence, or evidence")
			}
			got.Extensions["aip.test"] = json.RawMessage(`true`)
			if len(baseline.Extensions) != 0 || len(call.Extensions) != 0 {
				t.Fatal("present-empty map is shared by the two views or input")
			}
			if authority == "item" {
				if len(baseline.Items) != 2 || baseline.Items[1].Reference == nil || baseline.Items[1].Reference.ID != "id-0" || len(got.Items) != 3 {
					t.Fatal("filtered reference cleanup changed")
				}
				got.Items[1].Content[0].Text = "projected mutation"
				baseline.Items[1].Reference.ID = "baseline mutation"
				if baseline.Items[0].Content[0].Text != "bench-item-0" || call.Items[0].Content[0].Text != "bench-item-0" || got.Items[2].Reference.ID != "id-0" || call.Items[3].Reference.ID != "id-0" {
					t.Fatal("item storage is shared by the two views or input")
				}
			} else {
				if len(baseline.Items) != 1 || len(got.Items) != 2 {
					t.Fatal("enveloped filtered view changed")
				}
				got.Items[0].Content[0].Text = "projected mutation"
				if baseline.Items[0].Content[0].Text != "bench-msg-0" || call.Items[0].Content[0].Text != "bench-msg-0" {
					t.Fatal("enveloped storage is shared by the two views or input")
				}
			}
		})
	}
}

func TestReassert_DerivedBaselineMatchesExplicitFilter(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		name := "enveloped"
		benchMsgs := []aipapi.Message{textMessage(aipapi.RoleUser, "bench-msg-0"), textMessage(aipapi.RoleUser, "bench-msg-1")}
		call := itemsCallFromMessages(nil, benchMsgs...)
		excluded, err := cp.MessageIdentityOf(benchMsgs[1])
		if ordered {
			name = "item"
			call = benchCallWithItems(2)
			excluded, err = cp.ItemIdentityOf(call.Items[1])
			call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindItemReference, ID: "ref-removed", Reference: &aipapi.ItemReference{ID: "id-1"}})
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Run(name, func(t *testing.T) {
			snap := benchSnapshot64Overlays256KiB()
			snap.Steering = snap.Steering[:1]
			snap.NeverBackend = []cp.Tag{{Identity: excluded}}
			_, ev, err := cp.Project(call, snap)
			if err != nil {
				t.Fatal(err)
			}
			late := aipapi.CloneCall(call)
			filtered, err := cp.FilterNeverBackend(late, snap)
			if err != nil {
				t.Fatal(err)
			}
			want, wantEv, wantErr := cp.Reassert(late, snap, ev.Provenance, filtered)
			got, gotEv, gotErr := cp.Reassert(late, snap, ev.Provenance, aipapi.Call{})
			if wantErr != nil || gotErr != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotEv, wantEv) {
				t.Fatalf("derived baseline differs: explicit=%v derived=%v", wantErr, gotErr)
			}
		})
	}
}

func TestProjectWithFilteredBaseline_DistinguishesBaselineFailure(t *testing.T) {
	call := benchCallWithItems(1)
	excluded, err := cp.ItemIdentityOf(call.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	snap := benchSnapshot64Overlays256KiB()
	snap.Steering = snap.Steering[:1]
	snap.NeverBackend = []cp.Tag{{Identity: excluded}}
	_, wantErr := cp.FilterNeverBackend(call, snap)
	projected, ev, _, baselineErr, err := cp.ProjectWithFilteredBaseline(call, snap)
	if err != nil || ev == nil || len(projected.Items) != 1 || !errors.Is(wantErr, cp.ErrProjectionFailed) || !errors.Is(baselineErr, cp.ErrProjectionFailed) || baselineErr.Error() != wantErr.Error() {
		t.Fatalf("projected=%v; baseline=%v; stock baseline=%v", err, baselineErr, wantErr)
	}
}
