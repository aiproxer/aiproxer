package prefixreuse

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestChatEnvelopeStageOwnsOrderedGroups(t *testing.T) {
	arguments := `{"patch":"` + strings.Repeat("x", 300*1024) + `"}`
	quoted, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"role":"assistant","name":"agent","function_call":{"name":"work","arguments":` + string(quoted) + `}}`
	name := "agent"
	envelope := &aipapi.MessageEnvelope{GroupID: "chat-message-v1:fixture", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleAssistant, Name: &name, ToolCorrelationUnavailable: true}
	items := []DecodedItem{{SourceIndex: 0, Outcome: DecodedItems, Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, MessageEnvelope: envelope, ToolCall: &aipapi.ToolCallItem{CallID: "chat-function-0", Name: "work", Arguments: arguments}}}}}
	want := items[0]
	want.Items = aipapi.CloneCall(aipapi.Call{Items: items[0].Items}).Items
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, testView(raw), items)
	*envelope.Name = "changed original"
	envelope.ToolCorrelationUnavailable = false
	lease := f.acquire(t, 2)
	got, err := lease.Verify(t.Context(), input(2), testView(raw))
	if err != nil || len(got.Items) != 1 || !reflect.DeepEqual(got.Items[0], want) {
		t.Fatalf("ordered group fidelity: %+v err=%v", got, err)
	}
	if err := (aipapi.Call{Items: got.Items[0].Items}).Validate(); err != nil {
		t.Fatalf("retained marked large call must validate: %v", err)
	}
	*got.Items[0].Items[0].MessageEnvelope.Name = "changed output"
	again, err := lease.Verify(t.Context(), input(2), testView(raw))
	if err != nil || !reflect.DeepEqual(again.Items[0], want) {
		t.Fatalf("shared descriptor backing: %+v err=%v", again, err)
	}
	lease.Release()
	f.s.Close()
	if f.b.Stats() != (BudgetStats{}) {
		t.Fatal("ordered group retention leaked charges")
	}
}
