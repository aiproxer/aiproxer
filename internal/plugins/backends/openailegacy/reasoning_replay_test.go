package openailegacy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func userTextItem(text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
}

func reasoningContentPart(dialect aipapi.ReasoningDialect, text string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: dialect, Text: text}}
}

func reasoningOnlyItem(id, text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindReasoning, ID: id, Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: text}}}
}

func namedEnvelope(group string, name *string, role aipapi.Role) *aipapi.MessageEnvelope {
	return &aipapi.MessageEnvelope{GroupID: group, Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: role, Name: name}
}

func TestParamsForCall_assistantReasoningChatDialect(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "reasoning-replay",
		Items: []aipapi.Item{
			userTextItem("hi"),
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"), {Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("RED: ParamsForCall must encode assistant PartReasoning: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"reasoning_content":"think"`) {
		t.Fatalf("RED: chat replay body must include reasoning_content, got %s", s)
	}
}

func TestParamsForCall_encodesReasoningAndAnswerWithinOneMessage(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "reasoning-message",
		Items: []aipapi.Item{
			userTextItem("hi"),
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"), {Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("ParamsForCall: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 2 {
		t.Fatalf("chat messages = %d, want user + one assistant turn: %s", len(decoded.Messages), raw)
	}
	assistant := decoded.Messages[1]
	if assistant.Role != "assistant" || assistant.Content != "answer" || assistant.ReasoningContent != "think" {
		t.Fatalf("assistant turn = %+v, want one message carrying reasoning_content and content: %s", assistant, raw)
	}
}

func chatParamsJSON(t *testing.T, call *aipapi.Call) string {
	t.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-4o-mini"}}
	p, err := backend.ParamsForCall(call, cand)
	if err != nil {
		t.Fatalf("ParamsForCall: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestParamsForCall_keepsRefusalHistorySeparate pins that two refused assistant
// turns stay separate messages instead of becoming one unsupported history.
// The reasoning-only assistant item ahead of them folds onto the first
// refusal turn, exactly as a bare reasoning item already did before
// #3402 S1-1 extended the deferral to reasoning-only assistant groups;
// the two refusals themselves remain separate turns.
func TestParamsForCall_keepsRefusalHistorySeparate(t *testing.T) {
	t.Parallel()
	refusalItem := func(id, text string) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: text}}}
	}
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		refusalItem("m3", "no"),
		refusalItem("m4", "still no"),
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role             string          `json:"role"`
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("chat body: %v (%s)", err, raw)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("chat messages = %d, want user plus two assistant turns: %s", len(decoded.Messages), raw)
	}
	if decoded.Messages[1].ReasoningContent != "think" {
		t.Fatalf("folded reasoning_content = %q, want %q: %s", decoded.Messages[1].ReasoningContent, "think", raw)
	}
	refusal := func(i int) string {
		var content []struct {
			Type    string `json:"type"`
			Refusal string `json:"refusal"`
		}
		if err := json.Unmarshal(decoded.Messages[i].Content, &content); err != nil || len(content) != 1 || content[0].Type != "refusal" {
			return ""
		}
		return content[0].Refusal
	}
	if refusal(1) != "no" || refusal(2) != "still no" {
		t.Fatalf("refusals = %+v: %s", decoded.Messages, raw)
	}
}

func TestParamsForCall_doesNotMergeConflictingParticipantNames(t *testing.T) {
	t.Parallel()
	reasoner, answer := "reasoner", "answerer"
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("reasoner-turn", &reasoner, aipapi.RoleAssistant), Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("answerer-turn", &answer, aipapi.RoleAssistant), Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role string `json:"role"`
			Name string `json:"name"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("chat body: %v (%s)", err, raw)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("chat messages = %d, want user plus two assistant turns: %s", len(decoded.Messages), raw)
	}
	if decoded.Messages[1].Name != "reasoner" || decoded.Messages[2].Name != "answerer" {
		t.Fatalf("participant names = %+v, want both preserved: %s", decoded.Messages, raw)
	}
}

// TestParamsForCall_keepsDistinctReasoningOnlyAndNamedVisibleTurnsSeparate pins
// the no-fabricated-history contract for natural Chat history: a reasoning-only
// assistant message and the following independent named visible message are two
// turns. Adjacency is not same-turn provenance, so the reasoning must not be
// reassigned into the named message (or the name onto the reasoning message).
func TestParamsForCall_keepsDistinctReasoningOnlyAndNamedVisibleTurnsSeparate(t *testing.T) {
	t.Parallel()
	answer := "answerer"
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		reasoningOnlyItem("m2", "think"),
		{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("answerer-turn", &answer, aipapi.RoleAssistant), Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role             string `json:"role"`
			Name             string `json:"name"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("chat messages = %d, want user plus two distinct assistant turns: %s", len(decoded.Messages), raw)
	}
	if reasoning := decoded.Messages[1]; reasoning.ReasoningContent != "think" || reasoning.Content != "" || reasoning.Name != "" {
		t.Fatalf("reasoning-only turn = %+v, want reasoning_content beside empty content and no reassigned name: %s", reasoning, raw)
	}
	if visible := decoded.Messages[2]; visible.Content != "answer" || visible.Name != "answerer" || visible.ReasoningContent != "" {
		t.Fatalf("named visible turn = %+v, want its own content/name and no absorbed reasoning: %s", visible, raw)
	}
}

// TestParamsForCall_keepsTrailingReasoningOnlyTurnSeparate pins the trailing
// shape of the same contract: reasoning after a visible message is its own
// turn and must not be folded back into the preceding visible message.
func TestParamsForCall_keepsTrailingReasoningOnlyTurnSeparate(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
		reasoningOnlyItem("m3", "think"),
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("chat messages = %d, want user plus two distinct assistant turns: %s", len(decoded.Messages), raw)
	}
	if visible := decoded.Messages[1]; visible.Content != "answer" || visible.ReasoningContent != "" {
		t.Fatalf("visible turn = %+v, want content without trailing reasoning absorbed: %s", visible, raw)
	}
	if reasoning := decoded.Messages[2]; reasoning.ReasoningContent != "think" || reasoning.Content != "" {
		t.Fatalf("trailing reasoning turn = %+v, want reasoning_content beside empty content: %s", reasoning, raw)
	}
}

func TestParamsForCall_encodesNamedReasoningAndAnswerWithinOneMessage(t *testing.T) {
	t.Parallel()
	answer := "answerer"
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("answerer-turn", &answer, aipapi.RoleAssistant), Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"), {Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Name             string `json:"name"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("chat body: %v (%s)", err, raw)
	}
	if len(decoded.Messages) != 2 {
		t.Fatalf("chat messages = %d, want user plus one assistant turn: %s", len(decoded.Messages), raw)
	}
	if decoded.Messages[1].Name != "answerer" || decoded.Messages[1].Content != "answer" || decoded.Messages[1].ReasoningContent != "think" {
		t.Fatalf("assistant turn = %+v: %s", decoded.Messages[1], raw)
	}
}
