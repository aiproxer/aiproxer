package runtime

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
)

// itemToolCallConversation is the same conversation in item authority. Tool
// results carry no name, as the legacy projection produces them for chat tools.
func itemToolCallConversation() aipapi.Call {
	message := func(id string, role aipapi.Role, text string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	toolCall := func(callID, name string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindToolCall, ID: "tool-call-" + callID, Status: aipapi.ItemStatusCompleted,
			ToolCall: toolCallFixture(callID, name, json.RawMessage(`{}`)),
		}
	}
	toolResult := func(callID, output string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindToolResult, ID: "tool-result-" + callID, Status: aipapi.ItemStatusCompleted,
			ToolResult: &aipapi.ToolResultItem{CallID: callID, Output: output},
		}
	}
	return aipapi.Call{
		ID: "legacy-evidence",
		Items: []aipapi.Item{
			message("msg-0", aipapi.RoleUser, "finish the migration"),
			toolCall("call-1", "read_file"),
			toolResult("call-1", `"file body"`),
			toolCall("call-2", "attempt_completion"),
			toolResult("call-2", `"migration complete"`),
			message("msg-5", aipapi.RoleUser, "again?"),
		},
	}
}

// pendingActionNameIndex walks NormalizedItems for ItemKindToolCall and must
// yield the callID-to-name index of every prior tool call in the conversation.
func TestPendingActionNameIndex_itemToolCalls(t *testing.T) {
	t.Parallel()
	index := newResponsePipeline().pendingActionNameIndex(recvTurnFacts{baseline: itemToolCallConversation()}, nil)
	want := map[string]string{"call-1": "read_file", "call-2": "attempt_completion"}
	if !maps.Equal(index, want) {
		t.Fatalf("name index: got %v, want %v", index, want)
	}
}

// evidenceToolAction is the tool-facing part of an action fact. Message items
// keep their own ids, so comparing across authorities uses kind, call, name and
// status only.
type evidenceToolAction struct {
	Kind   aipapi.ItemKind
	CallID string
	Name   string
	Status aipapi.ItemStatus
}

// terminalDecisionActionFromItem and HasExplicitCompletion read
// ItemKindToolCall and ItemKindToolResult from NormalizedItems; the item
// conversation must yield the expected actions and explicit-completion
// evidence.
func TestTerminalDecisionEvidence_itemToolCalls(t *testing.T) {
	t.Parallel()
	attempt := &attemptSession{bleg: b2bua.BLegRecord{BLegID: "b-leg-2", ALegID: "a-leg-1", Seq: 2}}
	items := mustProjectTerminalDecisionEvidence(t, requestTerminalFacts{call: itemToolCallConversation()}, attempt, newResponsePipeline())

	if !items.ExplicitCompletion {
		t.Error("explicit completion must be true for the attempt_completion call with a correlated result")
	}
	if items.Objective != "again?" {
		t.Errorf("objective = %q, want the latest user text", items.Objective)
	}
	gotTools := toolActionsOf(items)
	if len(gotTools) != 2 || gotTools[0].Name != "read_file" || gotTools[1].Name != "attempt_completion" {
		t.Fatalf("tool actions = %+v, want the two named tool calls", gotTools)
	}
}

func toolActionsOf(ev terminaldecision.Evidence) []evidenceToolAction {
	var out []evidenceToolAction
	for _, a := range ev.Actions[:ev.ActionCount] {
		if a.Kind == aipapi.ItemKindMessage {
			continue
		}
		out = append(out, evidenceToolAction{Kind: a.Kind, CallID: a.CallID, Name: a.Name, Status: a.Status})
	}
	return out
}
