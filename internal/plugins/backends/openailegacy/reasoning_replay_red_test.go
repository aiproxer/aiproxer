package openailegacy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func reasoningPart(dialect aipapi.ReasoningDialect, text string) aipapi.Part {
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect: dialect,
			Text:    text,
		},
	}
}

func TestParamsForCall_assistantReasoningChatDialect_RED(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "reasoning-replay",
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
			{
				Role: aipapi.RoleAssistant,
				Parts: []aipapi.Part{
					reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"),
					aipapi.TextPart("answer"),
				},
			},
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
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"),
				aipapi.TextPart("answer"),
			}},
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

func legacyFunctionCallPart(name string) aipapi.Part {
	return aipapi.Part{
		Kind:     aipapi.PartJSON,
		ToolName: name,
		Content:  json.RawMessage(`{"name":"` + name + `","arguments":"{}"}`),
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

func TestParamsForCall_keepsParallelVisibleAssistantTurnsSeparate(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{legacyFunctionCallPart("find")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{legacyFunctionCallPart("open")}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role         string `json:"role"`
			FunctionCall *struct {
				Name string `json:"name"`
			} `json:"function_call"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("chat body: %v (%s)", err, raw)
	}
	if len(decoded.Messages) != 4 {
		t.Fatalf("chat messages = %d, want user plus three assistant turns: %s", len(decoded.Messages), raw)
	}
	if fc := decoded.Messages[2].FunctionCall; fc == nil || fc.Name != "find" {
		t.Fatalf("first function_call = %+v: %s", fc, raw)
	}
	if fc := decoded.Messages[3].FunctionCall; fc == nil || fc.Name != "open" {
		t.Fatalf("second function_call = %+v: %s", fc, raw)
	}
}

// TestParamsForCall_keepsRefusalHistorySeparate pins that two refused assistant
// turns stay separate messages instead of becoming one unsupported history.
func TestParamsForCall_keepsRefusalHistorySeparate(t *testing.T) {
	t.Parallel()
	refusal := func(text string) aipapi.Part {
		return aipapi.Part{Kind: aipapi.PartRefusal, Text: text, ChatRefusalContent: aipapi.ChatRefusalContentArray}
	}
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{refusal("no")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{refusal("still no")}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []struct {
			Role    string `json:"role"`
			Refusal string `json:"refusal"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("chat body: %v (%s)", err, raw)
	}
	if len(decoded.Messages) != 4 {
		t.Fatalf("chat messages = %d, want user plus three assistant turns: %s", len(decoded.Messages), raw)
	}
	if decoded.Messages[2].Refusal != "no" || decoded.Messages[3].Refusal != "still no" {
		t.Fatalf("refusals = %+v: %s", decoded.Messages, raw)
	}
}

func TestParamsForCall_doesNotMergeConflictingParticipantNames(t *testing.T) {
	t.Parallel()
	reasoner, answer := "reasoner", "answerer"
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Name: &reasoner, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Role: aipapi.RoleAssistant, Name: &answer, Parts: []aipapi.Part{aipapi.TextPart("answer")}},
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
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Role: aipapi.RoleAssistant, Name: &answer, Parts: []aipapi.Part{aipapi.TextPart("answer")}},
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
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("answer")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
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
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Name: &answer, Parts: []aipapi.Part{
			reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think"),
			aipapi.TextPart("answer"),
		}},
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

func TestParamsForCall_doesNotMergeASuffixOfAnAmbiguousAssistantRun(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{legacyFunctionCallPart("find")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{legacyFunctionCallPart("open")}},
	}}
	raw := chatParamsJSON(t, &call)
	var decoded struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 4 {
		t.Fatalf("ambiguous assistant run must keep all three message boundaries, got %d: %s", len(decoded.Messages), raw)
	}
}
