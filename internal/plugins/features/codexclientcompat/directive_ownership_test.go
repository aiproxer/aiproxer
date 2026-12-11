package codexclientcompat

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func TestDirectiveOwnership_CompatReportsOnlyActualConstruction(t *testing.T) {
	for _, copied := range []bool{false, true} {
		t.Run(map[bool]string{false: "construction", true: "client marker copy"}[copied], func(t *testing.T) {
			msg := func(text string) aipapi.Message {
				return aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(text)}}
			}
			call := aipapi.Call{Instructions: []aipapi.Message{msg("Base instructions")}, Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}, Items: orderedFixtureItems([]aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}), Tools: []aipapi.ToolDef{{Name: "Read"}}, Extensions: map[string]json.RawMessage{extUserAgentKey: json.RawMessage(`"@mariozechner/pi-coding-agent/0.55.3"`)}}
			if copied {
				call.Instructions = []aipapi.Message{msg(piBridgeMarker)}
				call.Items = append(call.Items, itemsTextItem(aipapi.RoleSystem, piBridgeMarker))
			}
			state := conversationprojection.NewDirectiveState(call, true)
			ctx := conversationprojection.WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
			bus := corehooks.New(corehooks.Config{RequestPartHooks: []hooks.RequestPartHook{NewRequestPartHook(Config{})}})
			run := func() {
				t.Helper()
				if err := bus.RunRequestPartHooks(ctx, &call, hooks.PartMeta{BackendID: targetBackendID}); err != nil {
					t.Fatal(err)
				}
			}
			run()
			facts := state.Facts(call)
			count := 2
			if copied {
				count = 0
			}
			if !facts.Complete || !facts.SourceMappingComplete || len(facts.Owned) != count {
				t.Fatalf("facts=%+v", facts)
			}
			if !copied {
				positions := map[policydecision.DirectivePosition]bool{}
				for _, owned := range facts.Owned {
					positions[owned.Position] = true
				}
				if !positions[policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: 1}] || !positions[policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 0}] {
					t.Fatalf("wrong occurrence positions: %+v", facts)
				}
			}
			run()
			again := state.Facts(call)
			if len(again.Owned) != count || !again.Complete || !again.SourceMappingComplete {
				t.Fatalf("reapplication facts=%+v", again)
			}
			for i := range again.Owned {
				if again.Owned[i] != facts.Owned[i] {
					t.Fatal("existing marker created a new identity")
				}
			}
		})
	}
}
