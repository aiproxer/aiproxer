package aipapi_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCloneCall_deepCopiesSlicesAndOptionPointers(t *testing.T) {
	t.Parallel()
	temp := 0.5
	parallel := true
	var topK int64
	orig := aipapi.Call{
		Session: aipapi.SessionRef{Metadata: map[string]string{"tenant": "private"}},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "g", Count: 1, Role: aipapi.RoleUser, Name: new("participant")},
			Content:         []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Tools: []aipapi.ToolDef{{Name: "x", Parameters: []byte(`{}`)}},
		Options: aipapi.GenerationOptions{
			Temperature:       &temp,
			TopK:              &topK,
			Seed:              new(int64(0)),
			LogitBias:         new(map[string]int64{"42": 0}),
			StopSequences:     []string{"END"},
			Thinking:          &aipapi.ThinkingControl{Mode: aipapi.ThinkingEnabled, BudgetTokens: 1024},
			ParallelToolCalls: &parallel,
			ReasoningEffort:   "high",
			Verbosity:         aipapi.VerbosityHigh,
		},
	}
	cl := aipapi.CloneCall(orig)
	cl.Items[0].Content[0].Text = "mutated"
	*cl.Options.Temperature = 0.1
	*cl.Options.TopK = 1
	*cl.Options.Seed = 9
	(*cl.Options.LogitBias)["42"] = 7
	*cl.Items[0].MessageEnvelope.Name = "mutated"
	cl.Options.StopSequences[0] = "mutated"
	cl.Options.Thinking.BudgetTokens = 2048
	*cl.Options.ParallelToolCalls = false
	cl.Tools[0].Name = "y"
	cl.Session.Metadata["tenant"] = "mutated"

	if orig.Items[0].Content[0].Text != "hi" {
		t.Fatalf("items mutated")
	}
	if *orig.Options.Temperature != 0.5 {
		t.Fatalf("temperature pointer shared")
	}
	if *orig.Options.TopK != 0 || orig.Options.StopSequences[0] != "END" || orig.Options.Thinking.BudgetTokens != 1024 {
		t.Fatalf("generation controls shared: %+v", orig.Options)
	}
	if *orig.Options.Seed != 0 || (*orig.Options.LogitBias)["42"] != 0 || *orig.Items[0].MessageEnvelope.Name != "participant" {
		t.Fatalf("Chat fields shared between requests")
	}
	if !*orig.Options.ParallelToolCalls {
		t.Fatalf("parallel pointer shared")
	}
	if orig.Tools[0].Name != "x" {
		t.Fatalf("tools slice shared")
	}
	if orig.Session.Metadata["tenant"] != "private" {
		t.Fatalf("session metadata map shared")
	}
	if orig.Options.Verbosity != aipapi.VerbosityHigh {
		t.Fatalf("verbosity should be copied")
	}
}

func TestCloneCallPreservesEmptyContainersWithoutSharingCapacity(t *testing.T) {
	t.Parallel()
	if got := aipapi.CloneCall(aipapi.Call{}); !reflect.DeepEqual(got, aipapi.Call{}) {
		t.Errorf("nil containers changed: %#v", got)
	}
	for name, call := range map[string]aipapi.Call{
		"continuation": {Items: []aipapi.Item{}, PreviousResponseID: "previous"},
		"items": {
			Instructions: []aipapi.Message{},
			Items: []aipapi.Item{
				{Content: []aipapi.ContentPart{}},
				{Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON}}},
			},
			Tools:              []aipapi.ToolDef{{Parameters: json.RawMessage{}}},
			Extensions:         map[string]json.RawMessage{"empty": {}, "absent": nil},
			SemanticExtensions: []aipapi.SemanticExtension{{Data: json.RawMessage{}}},
		},
		"empty catalog": {Tools: []aipapi.ToolDef{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := aipapi.CloneCall(call); !reflect.DeepEqual(got, call) {
				t.Errorf("clone changed container presence: got %#v, want %#v", got, call)
			}
		})
	}

	allowed := []string{"original"}
	partData, toolData := json.RawMessage("1"), json.RawMessage("2")
	carriers := []aipapi.SemanticExtension{{Type: "original"}}
	clone := aipapi.CloneCall(aipapi.Call{
		ToolChoice:         aipapi.ToolChoice{AllowedTools: allowed[:0]},
		Items:              []aipapi.Item{{Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Opaque: partData[:0]}}}}},
		Tools:              []aipapi.ToolDef{{Parameters: toolData[:0]}},
		SemanticExtensions: carriers[:0],
	})
	clone.ToolChoice.AllowedTools = append(clone.ToolChoice.AllowedTools, "new")
	clone.Items[0].Content[0].Reasoning.Opaque = append(clone.Items[0].Content[0].Reasoning.Opaque, '3')
	clone.Tools[0].Parameters = append(clone.Tools[0].Parameters, '4')
	clone.SemanticExtensions = append(clone.SemanticExtensions, aipapi.SemanticExtension{Type: "new"})
	if allowed[0] != "original" || string(partData) != "1" || string(toolData) != "2" || carriers[0].Type != "original" {
		t.Errorf("append to empty clone changed backing storage: %v %s %s %v", allowed, partData, toolData, carriers)
	}
}

func TestCloneGenerationOptionsPreservesStopSequencePresence(t *testing.T) {
	t.Parallel()
	if aipapi.CloneGenerationOptions(aipapi.GenerationOptions{}).StopSequences != nil {
		t.Fatal("omitted stop sequences must stay absent")
	}
	cloned := aipapi.CloneGenerationOptions(aipapi.GenerationOptions{StopSequences: []string{}})
	if cloned.StopSequences == nil || len(cloned.StopSequences) != 0 {
		t.Fatal("explicit empty stop sequences must stay present and empty")
	}
}

func TestCloneCall_preservesNilReasoningOpaque(t *testing.T) {
	t.Parallel()
	orig := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{
				Kind: aipapi.ContentPartReasoning,
				Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
					Text:    "t",
					Opaque:  nil,
				},
			}},
		}},
	}
	cl := aipapi.CloneCall(orig)
	if cl.Items[0].Content[0].Reasoning == nil {
		t.Fatal("cloned Reasoning missing")
	}
	if cl.Items[0].Content[0].Reasoning.Opaque != nil {
		t.Fatalf("nil Opaque must stay nil, got %#v", cl.Items[0].Content[0].Reasoning.Opaque)
	}
}

func TestCloneCall_preservesEmptyNonNilReasoningOpaque(t *testing.T) {
	t.Parallel()
	empty := json.RawMessage{}
	orig := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{
				Kind: aipapi.ContentPartReasoning,
				Reasoning: &aipapi.ReasoningPart{
					Dialect:   aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
					Signature: "sig",
					Opaque:    empty,
				},
			}},
		}},
	}
	cl := aipapi.CloneCall(orig)
	if cl.Items[0].Content[0].Reasoning == nil {
		t.Fatal("clone lost Reasoning")
	}
	if cl.Items[0].Content[0].Reasoning.Opaque == nil {
		t.Fatal("clone must preserve empty non-nil Opaque (not coerce to nil)")
	}
	if !reflect.DeepEqual(orig.Items[0].Content[0].Reasoning.Opaque, cl.Items[0].Content[0].Reasoning.Opaque) {
		t.Fatalf("empty Opaque DeepEqual failed: orig=%#v clone=%#v",
			orig.Items[0].Content[0].Reasoning.Opaque, cl.Items[0].Content[0].Reasoning.Opaque)
	}
	if !reflect.DeepEqual(orig.Items[0].Content[0].Reasoning, cl.Items[0].Content[0].Reasoning) {
		t.Fatal("cloned ReasoningPart must DeepEqual original when Opaque is empty non-nil")
	}
}

func TestCloneCall_deepCopiesAllowedToolsSubset(t *testing.T) {
	t.Parallel()
	orig := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Tools: []aipapi.ToolDef{{Name: "fn1"}, {Name: "fn2"}},
		ToolChoice: aipapi.ToolChoice{
			Mode:         aipapi.ToolChoiceAuto,
			AllowedTools: []string{"fn1", "fn2"},
		},
	}
	cl := aipapi.CloneCall(orig)
	cl.ToolChoice.AllowedTools[0] = "mutated"
	if orig.ToolChoice.AllowedTools[0] != "fn1" {
		t.Fatalf("allowed tools slice shared: %v", orig.ToolChoice.AllowedTools)
	}
	if len(orig.ToolChoice.AllowedTools) != 2 {
		t.Fatalf("subset length changed: %v", orig.ToolChoice.AllowedTools)
	}
}

// TestEventClone_ReleasesEmptySliceBackingArrays proves the withhold queue's
// deep copy cannot retain the producer's large backing arrays behind empty
// slices: every slice reachable from Event.Clone is independently owned. One
// recursive reflection walker covers every slice and pointer leaf so a new
// nested field fails here until Clone detaches it.
func TestEventClone_ReleasesEmptySliceBackingArrays(t *testing.T) {
	t.Parallel()
	checkEventClone(t, collectEventLeaves(t))
}
