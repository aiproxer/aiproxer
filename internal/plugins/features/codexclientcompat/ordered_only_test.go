package codexclientcompat

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := &aipapi.Call{Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}, Items: []aipapi.Item{itemsTextItem(aipapi.RoleUser, "hi")}, Tools: []aipapi.ToolDef{{Name: "bash"}}, Extensions: map[string]jsoncodec.RawMessage{extAgentKey: jsoncodec.RawMessage(`"opencode"`)}}
	legacy := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}}, Tools: call.Tools, Extensions: call.Extensions}
	ApplyCompat(&legacy)
	if len(legacy.Instructions) != 0 || len(legacy.Messages) != 1 {
		t.Fatal("legacy mutation remains active")
	}
	ApplyCompat(call)
	if len(call.Items) != 2 || !strings.Contains(itemText(call.Items[0]), openCodeBridgeMarker) || call.Messages != nil {
		t.Fatalf("ordered bridge missing: %+v", call)
	}
}
