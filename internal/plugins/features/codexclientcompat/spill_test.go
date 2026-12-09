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
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(harness)}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(kept)}},
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "orphan", Content: json.RawMessage(raw)}}},
	}}
	spilled := aipapi.CloneCall(call)
	for i, s := range []string{harness, kept} {
		spilled.Messages[i].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: store(s)}
	}
	keptBlob := spilled.Messages[1].Parts[0].TextBlob
	spilled.Messages[2].Parts[0].Content, spilled.Messages[2].Parts[0].ContentBlob = nil, store(raw)
	broken := aipapi.CloneCall(spilled)
	hook := NewRequestPartHook(Config{})
	for _, c := range []*aipapi.Call{&call, &spilled} {
		if err := hook.HandleRequestParts(t.Context(), c, sdk.PartMeta{BackendID: targetBackendID}); err != nil {
			t.Fatal(err)
		}
		if len(c.Messages) != 3 || c.Messages[1].Role != aipapi.RoleUser || !strings.HasSuffix(c.Messages[2].Parts[0].Text, "\n"+raw) || !strings.Contains(c.Messages[0].Parts[0].Text, openCodeBridgeMarker) {
			t.Fatal("bridge lost the tail marker, history shape, or raw orphan result")
		}
	}
	if spilled.Messages[1].Parts[0].TextBlob != keptBlob {
		t.Fatal("bridge materialized an unchanged user part")
	}
	ordinary, err := convertOrphanedToolResult(aipapi.Part{Kind: aipapi.PartToolResult, TextBlob: keptBlob})
	if err != nil || len(ordinary.Parts) != 1 || !strings.HasSuffix(ordinary.Parts[0].Text, "\n"+kept) {
		t.Fatalf("bridge did not preserve the ordinary orphan result: %v", err)
	}
	// Use a known harness and keep the only unreadable field in the orphan.
	broken.Extensions = map[string]json.RawMessage{extAgentKey: json.RawMessage(`"opencode"`)}
	broken.Messages[0].Parts[0] = aipapi.TextPart(harness)
	broken.Messages[1].Parts[0] = aipapi.TextPart(kept)
	original := broken.Messages[2].Parts[0].ContentBlob
	session.Close()
	if err := hook.HandleRequestParts(t.Context(), &broken, sdk.PartMeta{BackendID: targetBackendID}); !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("unreadable orphan result: %v", err)
	}
	if len(broken.Messages) != 3 || broken.Messages[2].Role != aipapi.RoleTool || broken.Messages[2].Parts[0].ContentBlob != original || IgnoresClampViaCodexUnsupportedGenParams(broken) {
		t.Fatal("failed conversion changed the original call")
	}
}
