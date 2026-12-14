package codexclientcompat

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := &aipapi.Call{Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}, Items: []aipapi.Item{itemsTextItem(aipapi.RoleUser, "hi")}, Tools: []aipapi.ToolDef{{Name: "bash"}}, Extensions: map[string]jsoncodec.RawMessage{extAgentKey: jsoncodec.RawMessage(`"opencode"`)}}
	ApplyCompat(call)
	if len(call.Items) != 2 || !strings.Contains(itemText(call.Items[0]), openCodeBridgeMarker) {
		t.Fatalf("ordered bridge missing: %+v", call)
	}
}
