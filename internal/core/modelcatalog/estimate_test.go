package modelcatalog_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestDefaultSizeEstimator_textOnly_available(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "hello"},
				{Kind: aipapi.ContentPartText, Text: " world"},
			},
		}},
	}
	got := est.Estimate(context.Background(), call)
	if !got.Available {
		t.Fatalf("expected available estimate, got %+v", got)
	}
	if got.Units != "bytes" {
		t.Fatalf("Units: got %q want bytes", got.Units)
	}
	if got.Input != 15 { // role ("user") + "hello" + " world"
		t.Fatalf("Input: got %d want 15", got.Input)
	}
	if got.Basis != modelcatalog.EstimateBasisCanonicalUTF8 {
		t.Fatalf("Basis: got %q", got.Basis)
	}
}

func TestDefaultSizeEstimator_SpilledContentHasSameRoutingSize(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("a", spill.Threshold)
	raw := `"` + text + `"`
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(s string) *aipapi.ContentBlob {
		t.Helper()
		src, err := session.Store(strings.NewReader(s), int64(len(s)))
		if err != nil || src == nil {
			t.Fatalf("store: source present=%v, error=%v", src != nil, err)
		}
		blob, err := aipapi.NewContentBlob(src)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	textBlob, rawBlob := store(text), store(raw)
	inline := []aipapi.Call{
		{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: raw}},
		}},
		{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileData: text}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: text}}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: text}},
		}},
	}
	for i, call := range inline {
		spilled := aipapi.CloneCall(call)
		if i == 0 {
			p := &spilled.Items[0].Content[0]
			p.Text, p.TextBlob = "", textBlob
			tr := spilled.Items[1].ToolResult
			tr.Output, tr.OutputBlob = "", rawBlob
		} else {
			p := &spilled.Items[0].Content[0]
			p.FileData, p.FileDataBlob = "", textBlob
			p = &spilled.Items[1].Content[0]
			p.Refusal, p.RefusalBlob = "", textBlob
			tr := spilled.Items[2].ToolResult
			tr.Output, tr.OutputBlob = "", textBlob
		}
		est := modelcatalog.DefaultSizeEstimator{}
		if got, want := est.Estimate(t.Context(), spilled), est.Estimate(t.Context(), call); got != want || !want.Available {
			t.Errorf("spilled estimate = %+v, inline = %+v", got, want)
		}
	}
}

func TestDefaultSizeEstimator_decisionPayloadCounts(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Decision: &aipapi.DecisionRequest{
		Evidence: json.RawMessage(`"data"`),
		Questions: []aipapi.DecisionQuestion{
			{ID: "yes", Kind: aipapi.DecisionKindNoul, Instructions: json.RawMessage(`"ask"`), TrueCriteria: json.RawMessage(`"ok"`), FalseCriteria: json.RawMessage(`"no"`)},
			{ID: "pick", Kind: aipapi.DecisionKindChoice, Options: []aipapi.DecisionOption{{Name: "a", Description: json.RawMessage(`"one"`)}}},
			{ID: "grade", Kind: aipapi.DecisionKindScore, Levels: []json.RawMessage{json.RawMessage(`"lo"`), json.RawMessage(`"hi"`)}},
		},
	}}
	est := modelcatalog.DefaultSizeEstimator{}
	got := est.EstimateRequestTokens(t.Context(), call)
	// Original JSON bytes: 6 evidence + 5 instruction + 8 noul criteria +
	// 5 option description + 8 score levels + 13 question/option label bytes.
	if !got.Available || got.Units != "bytes" || got.Input != 45 {
		t.Fatalf("decision estimate = %+v, want 45 available bytes", got)
	}
	call.Decision.Evidence = json.RawMessage(`"data-more"`)
	if got := est.Estimate(t.Context(), call); got.Input != 50 {
		t.Fatalf("larger decision estimate = %+v, want 50 bytes", got)
	}
}

func TestDefaultSizeEstimator_decisionCriteriaNamesCountWithoutDescriptions(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Decision: &aipapi.DecisionRequest{Evidence: json.RawMessage(`"x"`), Questions: []aipapi.DecisionQuestion{
		{ID: "q", Kind: aipapi.DecisionKindChoice, Options: []aipapi.DecisionOption{{Name: "very-long-option"}}},
	}}}
	got := (modelcatalog.DefaultSizeEstimator{}).Estimate(t.Context(), call)
	if !got.Available || got.Input != 20 { // 3 evidence + 1 question ID + 16 option name
		t.Fatalf("decision labels omitted from quote sizing: %+v", got)
	}
}

func TestDefaultSizeEstimator_instructions_counted(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	call := aipapi.Call{
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart("sys")},
		}},
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "u"}},
		}},
	}
	got := est.Estimate(context.Background(), call)
	if !got.Available || got.Input != 8 { // sys + role ("user") + u
		t.Fatalf("got %+v", got)
	}
}

func TestDefaultSizeEstimator_tools_add_bytes(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}},
		}},
		Tools: []aipapi.ToolDef{
			{Name: "fn", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}
	got := est.Estimate(context.Background(), call)
	if !got.Available {
		t.Fatalf("got %+v", got)
	}
	if got.Input <= 1 {
		t.Fatalf("expected tools to add bytes, got %d", got.Input)
	}
	if got.Basis != modelcatalog.EstimateBasisCanonicalUTF8AndTools {
		t.Fatalf("Basis: got %q want tools composite", got.Basis)
	}
}

func TestDefaultSizeEstimator_sessionHints_noContribution_unavailable(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	call := aipapi.Call{
		Session: aipapi.SessionRef{
			ResumeToken: "token",
		},
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
	}
	got := est.Estimate(context.Background(), call)
	if got.Available {
		t.Fatalf("expected unavailable when session contribution missing, got %+v", got)
	}
	if got.Basis != modelcatalog.EstimateBasisSessionContributionUnavailable {
		t.Fatalf("Basis: got %q", got.Basis)
	}
}

func TestDefaultSizeEstimator_sessionHints_withContribution_available(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	call := aipapi.Call{
		Session: aipapi.SessionRef{
			ResumeToken: "token",
		},
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ab"}},
		}},
	}
	ctx := modelcatalog.WithSessionSizeContribution(context.Background(), 100)
	got := est.Estimate(ctx, call)
	if !got.Available {
		t.Fatalf("got %+v", got)
	}
	if got.Input != 4+2+100 { // role ("user") + "ab" + contribution
		t.Fatalf("Input: got %d want 106", got.Input)
	}
	if got.Basis != modelcatalog.EstimateBasisCanonicalUTF8AndSession {
		t.Fatalf("Basis: got %q", got.Basis)
	}
}

func TestDefaultSizeEstimator_jsonPart_bytes(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	raw := json.RawMessage(`{"k":1}`)
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: string(raw)}},
		}},
	}
	got := est.Estimate(context.Background(), call)
	if !got.Available || got.Input != int64(len(raw))+int64(len(aipapi.RoleUser)) {
		t.Fatalf("got %+v", got)
	}
}

func TestDefaultSizeEstimator_countsReasoningParts(t *testing.T) {
	t.Parallel()
	est := modelcatalog.DefaultSizeEstimator{}
	opaque := json.RawMessage(`{"data":"x"}`)
	if !json.Valid(opaque) {
		t.Fatal("opaque must be valid JSON")
	}
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{
					Kind: aipapi.ContentPartReasoning,
					Reasoning: &aipapi.ReasoningPart{
						Dialect:   aipapi.ReasoningDialectOpenAIChatTextV1,
						Text:      "abcd",
						Signature: "sig",
						Opaque:    opaque,
					},
				},
				{Kind: aipapi.ContentPartText, Text: "xy"},
			},
		}},
	}
	got := est.Estimate(context.Background(), call)
	if !got.Available {
		t.Fatalf("expected available estimate, got %+v", got)
	}
	want := int64(len(aipapi.RoleAssistant)) + int64(len("abcd")+len("sig")+len(opaque)+len("xy"))
	if got.Input != want {
		t.Fatalf("Input=%d want %d (reasoning text+signature+opaque must participate in request sizing)", got.Input, want)
	}
}

func TestDefaultSizeEstimator_countsToolResultText(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("x", 4096)
	content := json.RawMessage(`{"ok":true}`)
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", Output: text, Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: string(content)}}},
	}}}
	got := (modelcatalog.DefaultSizeEstimator{}).Estimate(t.Context(), call)
	want := int64(len(text) + len(content) + len("call_1") + len("lookup"))
	if !got.Available || got.Input != want {
		t.Fatalf("tool-result estimate=%+v, want %d bytes including literal text", got, want)
	}
}

func TestDefaultSizeEstimator_itemAuthorityCountsToolResult(t *testing.T) {
	t.Parallel()
	output := strings.Repeat("x", 4096)
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "find the widget"}},
		},
		{
			Kind: aipapi.ItemKindToolCall, ID: "tc-1", Status: aipapi.ItemStatusCompleted,
			ToolCall: toolCallFixture("call-1", "lookup", json.RawMessage(`{"q":"widget"}`)),
		},
		{
			Kind: aipapi.ItemKindToolResult, ID: "tr-1", Status: aipapi.ItemStatusCompleted,
			ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Name: "lookup", Output: output},
		},
	}}
	if err := call.Validate(); err != nil {
		t.Fatalf("item-authority fixture is invalid: %v", err)
	}
	got := (modelcatalog.DefaultSizeEstimator{}).Estimate(context.Background(), call)
	if !got.Available || got.Input < int64(len(output)) {
		t.Fatalf("item-authority estimate=%+v, want at least the %d-byte tool result", got, len(output))
	}
}

func TestDefaultSizeEstimator_manySmallItemAuthorityItemsStaySmall(t *testing.T) {
	t.Parallel()
	items := make([]aipapi.Item, 600)
	for i := range items {
		items[i] = aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: "m-" + strconv.Itoa(i), Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}},
		}
	}
	call := aipapi.Call{Items: items}
	if err := call.Validate(); err != nil {
		t.Fatalf("small-item fixture is invalid: %v", err)
	}
	got := (modelcatalog.DefaultSizeEstimator{}).Estimate(context.Background(), call)
	if !got.Available || got.Input < 600 || got.Input >= 131072 {
		t.Fatalf("600 one-character items estimated as %+v; structural Go memory must not dominate prompt size", got)
	}
}
