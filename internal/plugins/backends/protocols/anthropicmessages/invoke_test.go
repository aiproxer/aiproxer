package anthropicmessages_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// orderedCall converts an ordinary legacy fixture to its ordered
// item-authority equivalent via the production candidate adaptation, so
// mapper tests exercise the ordered path at equal assertion strength.
func orderedCall(t *testing.T, call aipapi.Call) aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	ordered, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	if err != nil {
		t.Fatalf("adapt fixture to ordered: %v", err)
	}
	if !ordered.HasItemAuthority() {
		t.Fatal("fixture must carry item authority after adaptation")
	}
	return ordered
}

func TestParamsForCall_textOnly(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "t1",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
		Route: aipapi.RouteIntent{Selector: "anthropic:claude-3-5-haiku-20241022"},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "anthropic", Model: "claude-3-5-haiku-20241022"},
		Key:     "anthropic:claude-3-5-haiku-20241022",
	}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if string(p.Model) != "claude-3-5-haiku-20241022" {
		t.Fatalf("model: %s", p.Model)
	}
	if p.MaxTokens != 4096 {
		t.Fatalf("default max_tokens: %d", p.MaxTokens)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"model":"claude-3-5-haiku-20241022"`) || !strings.Contains(s, `"max_tokens":4096`) {
		t.Fatalf("marshaled params: %s", s)
	}
}

func TestParamsForCall_modelFromExtensions(t *testing.T) {
	t.Parallel()
	rawModel, _ := json.Marshal("claude-3-5-haiku-20241022")
	call := aipapi.Call{
		ID:         "t2",
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
		Extensions: map[string]json.RawMessage{"anthropic.model": rawModel},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "anthropic"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if string(p.Model) != "claude-3-5-haiku-20241022" {
		t.Fatalf("model: %s", p.Model)
	}
}

func TestParamsForCall_multimodalParts(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "t3",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "describe"}, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,AAA"}, {Kind: aipapi.ContentPartFileRef, FileRef: "data:application/pdf;base64,QUFB", FileMIME: "application/pdf", FileName: "minimal.pdf"}}}},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"type":"image"`) || !strings.Contains(s, `"type":"document"`) {
		t.Fatalf("expected multimodal markers, got: %s", s)
	}
}

func TestParamsForCall_emptyTextPartRejected(t *testing.T) {
	t.Parallel()
	// 2601-06A: the checked legacy projection rejects empty text parts at
	// validation, matching the ordered authority; no tolerant legacy path
	// remains in the mapper.
	call := aipapi.Call{
		ID:    "empty-text",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: ""}, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,AAA"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	if _, err := anthropicmessages.ParamsForCall(&call, cand); err == nil || !strings.Contains(err.Error(), "requires non-empty Text") {
		t.Fatalf("empty text part must be rejected by checked projection, got: %v", err)
	}
}

func TestParamsForCall_fileRefUnsupportedScheme_rejected(t *testing.T) {
	t.Parallel()
	// Claude PDF support, URL-based PDF document describes an online reference.
	// https://platform.claude.com/docs/en/build-with-claude/pdf-support#process-pdfs-with-claude
	call := aipapi.Call{
		ID:    "bad-file-ref",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}, {Kind: aipapi.ContentPartFileRef, FileRef: "file:///fixture.pdf", FileMIME: "application/pdf", FileName: "file.pdf"}}}},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	_, err := anthropicmessages.ParamsForCall(&call, cand)
	if err == nil {
		t.Fatal("expected error for unsupported file ref scheme")
	}
	if !strings.Contains(err.Error(), "data URL") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParamsForCall_toolsAndParallel(t *testing.T) {
	t.Parallel()
	parallel := false
	call := aipapi.Call{
		ID:    "tools",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "use a tool"}}}},
		Tools: []aipapi.ToolDef{{
			Name:        "get_weather",
			Description: "Weather lookup",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}},
		ToolChoice: aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto},
		Options:    aipapi.GenerationOptions{ParallelToolCalls: &parallel},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"name":"get_weather"`) {
		t.Fatalf("expected tool name: %s", s)
	}
	if !strings.Contains(s, `"disable_parallel_tool_use":true`) {
		t.Fatalf("expected disable_parallel_tool_use when ParallelToolCalls is false: %s", s)
	}
	_ = p
}

func TestParamsForCall_systemInstructions(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "sys",
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart("You are concise.")},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "You are concise.") {
		t.Fatalf("system prompt missing: %s", raw)
	}
}

// TestParamsForCall_developerRoleCoercedToUserKeepingPosition pins the modeled
// downgrade for the canonical developer role on the Anthropic wire, whose
// Messages role vocabulary this adapter maps as user|assistant only.
//
// aipapi.RoleDeveloper carries proxy-owned continuation steering text
// (internal/core/runtime/terminal_decision_continuation.go places it at
// AfterIngressTail). Anthropic has no developer message role, so the message is
// deliberately coerced to a user turn rather than rejected: the loss is that the
// provider reads proxy-owned instruction text as a client utterance, and the
// canonical role survives only in the proxy's own record, never on the wire.
//
// The downgrade is bounded on purpose. The steering message is never hoisted into
// System: a mid-conversation system block is model-gated, placement-constrained,
// and would destroy the trajectory ordering the generic runtime depends on. The
// message therefore keeps its ordered position in Messages, which this test pins
// together with the exact coerced wire role.
func TestParamsForCall_developerRoleCoercedToUserKeepingPosition(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "dev-role",
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart("stable instruction")},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "U1"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "A1"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "STEER-NOW"}}}},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("canonical developer role must be encodable on the Anthropic wire, got error: %v", err)
	}

	// The coerced wire role, pinned exactly: no developer role reaches the wire.
	wantRoles := []string{"user", "assistant", "user"}
	if len(p.Messages) != len(wantRoles) {
		t.Fatalf("wire messages len %d, want %d (steering must keep its own turn)", len(p.Messages), len(wantRoles))
	}
	for i, want := range wantRoles {
		if got := string(p.Messages[i].Role); got != want {
			t.Fatalf("wire message %d role %q, want %q", i, got, want)
		}
	}

	// Position preservation: the steering text is still the last trajectory turn.
	last := p.Messages[len(p.Messages)-1]
	if len(last.Content) != 1 || last.Content[0].OfText == nil || last.Content[0].OfText.Text != "STEER-NOW" {
		t.Fatalf("steering text not preserved at its ordered position: %+v", last)
	}

	// Position preservation, negatively: steering text must not be hoisted into System.
	for i, block := range p.System {
		if strings.Contains(block.Text, "STEER-NOW") {
			t.Fatalf("system block %d hoisted mid-conversation steering text: %q", i, block.Text)
		}
	}
	if len(p.System) != 1 || p.System[0].Text != "stable instruction" {
		t.Fatalf("system blocks must stay top-level instructions only, got %+v", p.System)
	}
}

// TestParamsForCall_everyCanonicalRoleMapsToItsWireRole pins the complete
// canonical-role translation on this adapter's wire, one canonical message per
// role, because the role vocabulary is Anthropic's provider contract rather than
// a canonical one. Every previously mapped role keeps its exact wire role, a
// mid-history system message stays system, and the default arm still rejects an
// unknown role.
func TestParamsForCall_everyCanonicalRoleMapsToItsWireRole(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		items     []aipapi.Item
		wantRole  string
		wantError string
	}{
		{
			name:     "user",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "U"}}}},
			wantRole: "user",
		},
		{
			name:     "assistant",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "A"}}}},
			wantRole: "assistant",
		},
		{
			name:     "developer",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleDeveloper, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "role-map-developer", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleDeveloper}, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "D"}}}},
			wantRole: "user",
		},
		{
			name:     "tool",
			items:    []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "m1", Status: aipapi.ItemStatusCompleted, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "role-map-tool", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleTool, ToolCorrelationUnavailable: true}, ToolResult: &aipapi.ToolResultItem{CallID: "call_role_map", Name: "bash", Output: "ok"}}},
			wantRole: "user",
		},
		{
			name: "system mid-conversation stays system",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "U"}}},
				{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "S"}}},
			},
			wantRole: "system",
		},
		{
			name:      "unknown role still rejected",
			items:     []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.Role("bogus"), Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "X"}}}},
			wantError: `invalid role "bogus"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				ID:    "role-map-" + tc.name,
				Items: tc.items,
			}
			cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
			p, err := anthropicmessages.ParamsForCall(&call, cand)
			if tc.wantError != "" {
				if err == nil {
					t.Fatalf("canonical role %q must still fail, got params %+v", tc.items[len(tc.items)-1].Role, p)
				}
				if !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("canonical role %q error %q, want it to contain %q", tc.items[len(tc.items)-1].Role, err.Error(), tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("canonical role %q must be encodable, got error: %v", tc.wantRole, err)
			}
			if len(p.Messages) != len(tc.items) {
				t.Fatalf("canonical role %q produced %d wire messages, want %d", tc.wantRole, len(p.Messages), len(tc.items))
			}
			last := p.Messages[len(p.Messages)-1]
			if got := string(last.Role); got != tc.wantRole {
				t.Fatalf("canonical role %q mapped to wire role %q, want %q", tc.wantRole, got, tc.wantRole)
			}
		})
	}
}

func TestUpstreamError_returnsAPIError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`))
	}))
	t.Cleanup(srv.Close)

	cli := anthropic.NewClient(
		option.WithBaseURL(srv.URL),
		option.WithAPIKey(testkit.SyntheticAnthropicAPIKey),
	)
	_, err := cli.Messages.New(context.Background(), anthropic.MessageNewParams{
		Model:     anthropic.Model("claude-3-5-haiku-20241022"),
		MaxTokens: 8,
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock("x")),
		},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *anthropic.Error, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: %d", apiErr.StatusCode)
	}
}

func TestParamsForCall_mergesMultipleToolResults(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "multi-tool",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "run commands"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "bash", Arguments: string(json.RawMessage(`{"command":"git status"}`))}}, {Kind: aipapi.ItemKindToolCall, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_2", Name: "bash", Arguments: string(json.RawMessage(`{"command":"git diff"}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m4", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Output: "clean"}}, {Kind: aipapi.ItemKindToolResult, ID: "m5", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_2", Output: "diff clean"}}},
	}
	call = orderedCall(t, call)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "qwen3.8-max"}}
	p, err := anthropicmessages.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Messages) != 3 {
		t.Fatalf("expected 3 messages after merging consecutive tool results, got %d", len(p.Messages))
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"tool_use_id":"call_1"`) || !strings.Contains(s, `"tool_use_id":"call_2"`) {
		t.Fatalf("marshaled params missing tool_use_ids: %s", s)
	}
}

func TestParamsForCall_toolResultText(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		result aipapi.ToolResultItem
		want   string
	}{
		{
			name:   "encoded text",
			result: aipapi.ToolResultItem{Output: string(json.RawMessage(`"{\"available\":true}"`)), RawOutput: true},
			want:   `{"available":true}`,
		},
		{
			name:   "structured result",
			result: aipapi.ToolResultItem{Output: string(json.RawMessage(`{"available": true}`)), RawOutput: true},
			want:   `{"available": true}`,
		},
		{
			name:   "native text",
			result: aipapi.ToolResultItem{Output: "in stock"},
			want:   "in stock",
		},
		{
			name:   "empty encoded text",
			result: aipapi.ToolResultItem{Output: string(json.RawMessage(`""`)), RawOutput: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := tc.result
			result.CallID = "toolu_inventory"
			call := &aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Check the inventory."}}},
				{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "toolu_inventory", Name: "lookup", Arguments: string(json.RawMessage(`{}`))}},
				{Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &result},
			}}
			candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-3-5-haiku-20241022"}}
			params, err := anthropicmessages.ParamsForCall(call, candidate)
			if err != nil {
				t.Fatal(err)
			}
			if len(params.Messages) != 3 || len(params.Messages[2].Content) != 1 {
				t.Fatalf("expected one tool-result block in the third message, got %+v", params.Messages)
			}
			block := params.Messages[2].Content[0].OfToolResult
			if block == nil || block.ToolUseID != result.CallID {
				t.Fatalf("unexpected tool-result block: %+v", block)
			}
			if tc.want == "" {
				if len(block.Content) != 0 {
					t.Fatalf("expected no content for an empty result, got %+v", block.Content)
				}
				return
			}
			if len(block.Content) != 1 || block.Content[0].OfText == nil {
				t.Fatalf("unexpected tool-result content: %+v", block.Content)
			}
			if got := block.Content[0].OfText.Text; got != tc.want {
				t.Fatalf("tool-result text = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAnthropicKnownThinkingConstraints(t *testing.T) {
	limit := 2048
	temperature := 1.0
	enabled := &aipapi.ThinkingControl{Mode: aipapi.ThinkingEnabled, BudgetTokens: 1024}
	adaptive := &aipapi.ThinkingControl{Mode: aipapi.ThinkingAdaptive}
	for _, tc := range []struct {
		name, model, base string
		opts              aipapi.GenerationOptions
		choice            aipapi.ToolChoice
		want              bool
	}{
		{"official manual and forced tool", "claude-sonnet-4-6", "https://api.anthropic.com", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: &limit}, aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, false},
		{"official adaptive and explicit legacy default temperature", "claude-opus-4-7", "https://api.anthropic.com", aipapi.GenerationOptions{Thinking: adaptive, MaxOutputTokens: &limit, Temperature: &temperature}, aipapi.ToolChoice{}, true},
		{"Anthropic-compatible manual budget at cap", "claude-sonnet-4-6", "https://fixture.invalid", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: new(1024)}, aipapi.ToolChoice{}, false},
		{"official manual and named tool", "claude-sonnet-4-6", "https://api.anthropic.com", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: &limit}, aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: "read"}, false},
		{"official manual and auto", "claude-sonnet-4-6", "https://api.anthropic.com", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: &limit}, aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, true},
		{"official manual and none", "claude-sonnet-4-6", "https://api.anthropic.com", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: &limit}, aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, true},
		{"compatible manual within cap", "claude-sonnet-4-6", "https://fixture.invalid", aipapi.GenerationOptions{Thinking: enabled, MaxOutputTokens: &limit}, aipapi.ToolChoice{}, true},
		{"compatible manual at default cap", "claude-sonnet-4-6", "https://fixture.invalid", aipapi.GenerationOptions{Thinking: &aipapi.ThinkingControl{Mode: aipapi.ThinkingEnabled, BudgetTokens: 4096}}, aipapi.ToolChoice{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := aipapi.Call{
				Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "fixture"}}}},
				ToolChoice: tc.choice, Options: tc.opts,
			}
			if tc.choice.Mode != "" && tc.choice.Mode != aipapi.ToolChoiceNone {
				call.Tools = []aipapi.ToolDef{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
			}
			// ToolChoiceNone beside declared tools fails canonical validation
			// (2601-06A checked projection), so the none case declares no tools.
			// The subject is generation-control resolution, not wire mapping.
			candidate := routing.AttemptCandidate{Primary: routing.Primary{Backend: "anthropic", Model: tc.model}}
			backend := anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: tc.base, APIKey: "fixture"})
			support := backend.ResolveGenerationControlSupport(t.Context(), call, candidate)
			params, err := anthropicmessages.ParamsForCall(&call, candidate)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			if support.Thinking != tc.want {
				t.Fatalf("native candidate says thinking supported=%v, want %v. Unprojected wire=%s", support.Thinking, tc.want, raw)
			}
		})
	}
}

// Wire characterization (2601-01-02): shared leading-instruction splitting
// must consume item-authority calls through a checked per-call legacy view
// instead of reading only the legacy Messages field.
func TestSplitOpenAILeadingInstructions_orderedCallNonChatPreservesLeadingSystem(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Invocation: aipapi.Invocation{Operation: aipapi.OperationAnthropicMessages},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "s1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "be brief"}}},
			{Kind: aipapi.ItemKindMessage, ID: "u1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
		},
	}
	messages, leading, err := protocols.SplitOpenAILeadingInstructions(&call)
	if err != nil {
		t.Fatalf("ordered split: %v", err)
	}
	if len(leading) != 0 {
		t.Fatalf("leading = %v, want none for non-Chat operations", leading)
	}
	if len(messages) != 2 || messages[0].Role != aipapi.RoleSystem || len(messages[0].Parts) == 0 || messages[0].Parts[0].Text != "be brief" {
		t.Fatalf("leading system item must survive in returned messages, got %+v", messages)
	}
}

func TestSplitOpenAILeadingInstructions_orderedCall(t *testing.T) {
	t.Parallel()
	textItem := func(id string, role aipapi.Role, text string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	cases := []struct {
		name    string
		items   []aipapi.Item
		want    []string
		wantErr bool
	}{
		{
			name: "leading system items split",
			items: []aipapi.Item{
				textItem("s1", aipapi.RoleSystem, "be brief"),
				textItem("s2", aipapi.RoleSystem, "be kind"),
				textItem("u1", aipapi.RoleUser, "hello"),
				textItem("a1", aipapi.RoleAssistant, "hi"),
			},
			want: []string{"be brief", "be kind"},
		},
		{
			name: "no leading system",
			items: []aipapi.Item{
				textItem("u1", aipapi.RoleUser, "hello"),
			},
		},
		{
			name: "system only rejected",
			items: []aipapi.Item{
				textItem("s1", aipapi.RoleSystem, "only"),
			},
			wantErr: true,
		},
		{
			name: "mid-history system stays in messages",
			items: []aipapi.Item{
				textItem("u1", aipapi.RoleUser, "hello"),
				textItem("s1", aipapi.RoleSystem, "mid"),
				textItem("u2", aipapi.RoleUser, "next"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
				Items:      tc.items,
			}
			messages, leading, err := protocols.SplitOpenAILeadingInstructions(&call)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want rejection, got messages=%+v leading=%v", messages, leading)
				}
				return
			}
			if err != nil {
				t.Fatalf("ordered split: %v", err)
			}
			if len(leading) != len(tc.want) {
				t.Fatalf("leading = %v, want %v", leading, tc.want)
			}
			for i, want := range tc.want {
				if leading[i] != want {
					t.Fatalf("leading[%d] = %q, want %q", i, leading[i], want)
				}
			}
			// Remaining messages must carry the non-leading trajectory in order.
			wantTexts := map[string]bool{}
			for _, item := range tc.items {
				for _, cp := range item.Content {
					wantTexts[cp.Text] = true
				}
			}
			for _, text := range tc.want {
				delete(wantTexts, text)
			}
			if len(messages) != len(wantTexts) {
				t.Fatalf("messages = %+v, want %d remaining turns", messages, len(wantTexts))
			}
			for _, msg := range messages {
				if len(msg.Parts) != 1 || !wantTexts[msg.Parts[0].Text] {
					t.Fatalf("unexpected remaining message %+v", msg)
				}
				delete(wantTexts, msg.Parts[0].Text)
			}
			if len(wantTexts) != 0 {
				t.Fatalf("dropped trajectory texts: %v", wantTexts)
			}
		})
	}
}
