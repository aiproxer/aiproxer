package prefixreuse

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Delta staging must retain exactly what full-copy staging retains: the same
// raw history and decoded items, and therefore byte-identical canonical calls,
// projection identities, compaction facts and billable freezes.
func TestStaging_DeltaMatchesFullCopyOutputs(t *testing.T) {
	const (
		a = `{"role":"user","content":"alpha"}`
		b = `{"role":"assistant","content":"bravo"}`
		c = `{"role":"user","name":"n","content":"suffix"}`
		d = `{"role":"user","content":"tail"}`
	)
	base := []DecodedItem{messageItem(0, "alpha"), messageItem(1, "bravo")}
	name := "n"
	suffix := []DecodedItem{messageItem(2, "suffix"), messageItem(3, "tail")}
	suffix[0].Message.Name = &name
	final := append(append([]DecodedItem{}, base...), suffix...)
	view1 := testView(a, b)
	view2 := testView(a, b, c, d)

	// Delta path: seed turn 1, verify turn 2, stage only the appended suffix.
	deltaStore := setup(t, nil, 1<<20, 8, time.Minute)
	deltaStore.start(t)
	seedDecoded(t, deltaStore, view1, base)
	l := deltaStore.acquire(t, 2)
	if _, err := l.Verify(t.Context(), input(2), view2); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("base pin refused")
	}
	deltaCandidate, ok := deltaStore.s.StageDecodedFrom(t.Context(), input(2), view2, final, pin)
	pin.Release()
	l.Release()
	if !ok {
		t.Fatal("delta staging refused")
	}
	if !deltaStore.s.Publish(t.Context(), deltaCandidate) {
		t.Fatal("delta publication refused")
	}

	// Full-copy path: stage the identical final history without sharing.
	fullStore := setup(t, nil, 1<<20, 8, time.Minute)
	fullStore.start(t)
	fullCandidate, ok := fullStore.s.StageDecoded(t.Context(), input(3), view2, final)
	if !ok {
		t.Fatal("full staging refused")
	}
	if !fullStore.s.Publish(t.Context(), fullCandidate) {
		t.Fatal("full publication refused")
	}

	read := func(f *fixture, n uint64) ([]DecodedItem, []byte) {
		t.Helper()
		lease := f.acquire(t, n)
		prefix, err := lease.Verify(t.Context(), input(n), view2)
		if err != nil {
			t.Fatal(err)
		}
		raw := lease.CopyHistory(t.Context(), ProbeInput{Request: lease.request})
		return prefix.Items, raw
	}
	deltaItems, deltaRaw := read(deltaStore, 10)
	fullItems, fullRaw := read(fullStore, 11)
	if !reflect.DeepEqual(deltaItems, fullItems) {
		t.Fatal("decoded items differ between delta and full staging")
	}
	if !reflect.DeepEqual(deltaRaw, fullRaw) {
		t.Fatal("raw history differs between delta and full staging")
	}

	call := func(items []DecodedItem) aipapi.Call {
		var out []aipapi.Item
		seq := 0
		for _, item := range items {
			if item.Outcome != DecodedMessage {
				continue
			}
			msg := item.Message
			converted := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("msg-%d", seq), Status: aipapi.ItemStatusCompleted, Role: msg.Role}
			seq++
			for _, part := range msg.Parts {
				converted.Content = append(converted.Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text, TextBlob: part.TextBlob})
			}
			group := []aipapi.Item{converted}
			aipapi.SetMessageEnvelopes(group, msg, aipapi.MessageOriginMessages)
			out = append(out, group...)
		}
		return aipapi.Call{Items: out}
	}
	deltaCall, fullCall := call(deltaItems), call(fullItems)
	deltaBytes, err := jsoncodec.Marshal(deltaCall)
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, err := jsoncodec.Marshal(fullCall)
	if err != nil {
		t.Fatal(err)
	}
	if string(deltaBytes) != string(fullBytes) {
		t.Fatal("canonical call bytes differ")
	}
	for i := range deltaCall.Items {
		deltaIdentity, err := conversationprojection.ItemIdentityOf(deltaCall.Items[i])
		if err != nil {
			t.Fatal(err)
		}
		fullIdentity, err := conversationprojection.ItemIdentityOf(fullCall.Items[i])
		if err != nil {
			t.Fatal(err)
		}
		if deltaIdentity != fullIdentity {
			t.Fatalf("message %d projection identity differs", i)
		}
	}
	deltaFacts, err := compactionfacts.ReadFactsFromCall(deltaCall)
	if err != nil {
		t.Fatal(err)
	}
	fullFacts, err := compactionfacts.ReadFactsFromCall(fullCall)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deltaFacts, fullFacts) {
		t.Fatal("compaction facts differ")
	}
	deltaBillable, err := checkpoint.FreezeBillable(deltaCall)
	if err != nil {
		t.Fatal(err)
	}
	fullBillable, err := checkpoint.FreezeBillable(fullCall)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deltaBillable, fullBillable) {
		t.Fatal("billable freeze differs")
	}
}
