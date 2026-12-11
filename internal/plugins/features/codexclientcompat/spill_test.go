package codexclientcompat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

func TestCompatSpillMatchesInlineWithoutChangingKeptContent(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(s string) *aipapi.ContentBlob {
		t.Helper()
		source, err := session.Store(strings.NewReader(s), int64(len(s)))
		if err != nil {
			t.Fatal(err)
		}
		b, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	padding := strings.Repeat("x", spill.Threshold)
	harness := strings.Repeat("x", spill.Threshold-4) + "OpenCode tools"
	kept := padding + "\nactual user message"
	raw := `{"out":"` + padding + `"}`
	call := aipapi.Call{Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}, Items: []aipapi.Item{
		itemsTextItem(aipapi.RoleSystem, harness),
		itemsTextItem(aipapi.RoleUser, kept),
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "orphan", Output: raw, RawOutput: true}},
	}}
	spilled := aipapi.CloneCall(call)
	for i, s := range []string{harness, kept} {
		spilled.Items[i].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: store(s)}
	}
	keptBlob := spilled.Items[1].Content[0].TextBlob
	spilled.Items[2].ToolResult.Output, spilled.Items[2].ToolResult.OutputBlob = "", store(raw)
	broken := aipapi.CloneCall(spilled)
	hook := NewRequestPartHook(Config{})
	for _, c := range []*aipapi.Call{&call, &spilled} {
		if err := hook.HandleRequestParts(t.Context(), c, sdk.PartMeta{BackendID: targetBackendID}); err != nil {
			t.Fatal(err)
		}
		if len(c.Items) != 3 || c.Items[1].Role != aipapi.RoleUser || !strings.HasSuffix(itemText(c.Items[2]), "\n"+raw) || !strings.Contains(itemText(c.Items[0]), openCodeBridgeMarker) || c.Messages != nil {
			t.Fatal("bridge lost the tail marker, history shape, or raw orphan result")
		}
	}
	if spilled.Items[1].Content[0].TextBlob != keptBlob {
		t.Fatal("bridge materialized an unchanged user part")
	}
	ordinary, err := convertOrphanedToolResultItem(aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{OutputBlob: keptBlob}})
	if err != nil || !strings.HasSuffix(itemText(ordinary), "\n"+kept) {
		t.Fatalf("ordinary orphan result: %v", err)
	}
	broken.Extensions = map[string]json.RawMessage{extAgentKey: json.RawMessage(`"opencode"`)}
	broken.Items[0] = itemsTextItem(aipapi.RoleSystem, harness)
	broken.Items[1] = itemsTextItem(aipapi.RoleUser, kept)
	original := broken.Items[2].ToolResult.OutputBlob
	session.Close()
	if err := hook.HandleRequestParts(t.Context(), &broken, sdk.PartMeta{BackendID: targetBackendID}); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("unreadable orphan result: %v", err)
	}
	if len(broken.Items) != 3 || broken.Items[2].Kind != aipapi.ItemKindToolResult || broken.Items[2].ToolResult.OutputBlob != original || IgnoresClampViaCodexUnsupportedGenParams(broken) {
		t.Fatal("failed conversion changed the original call")
	}
}
