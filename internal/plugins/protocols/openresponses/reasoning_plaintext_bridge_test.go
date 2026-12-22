package openresponses

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func summaryTexts3402(t *testing.T, raw jsoncodec.RawMessage) []map[string]any {
	t.Helper()
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("summary is not a JSON array: %v (%s)", err, raw)
	}
	return items
}

func TestBridgePlaintextReasoningPart_ChatText(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix"}
	out, ok := BridgePlaintextReasoningPart(rp)
	if !ok {
		t.Fatal("chat plaintext part must be bridgeable")
	}
	if out.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatalf("dialect = %q, want openresponses.reasoning.v1", out.Dialect)
	}
	if out.ID != "" {
		t.Fatalf("bridged part must be ID-less, got ID %q", out.ID)
	}
	if !out.SummaryPresent {
		t.Fatal("bridged part must carry SummaryPresent")
	}
	items := summaryTexts3402(t, out.Summary)
	if len(items) != 1 || items[0]["type"] != "summary_text" || items[0]["text"] != "plan the fix" {
		t.Fatalf("summary = %v, want one summary_text with exact plaintext", items)
	}
	if out.Text != "" || out.Signature != "" || len(out.Opaque) > 0 ||
		out.ContentPresent || len(out.Content) > 0 ||
		out.EncryptedContentPresent || len(out.EncryptedContent) > 0 || out.Status != "" {
		t.Fatalf("bridged part must carry no text/signature/opaque/content/encrypted/status carriers: %+v", out)
	}
}

func TestBridgePlaintextReasoningPart_AnthropicSignatureDropped(t *testing.T) {
	t.Parallel()
	rp := &aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      "deep thought",
		Signature: "sig-secret-3402",
	}
	out, ok := BridgePlaintextReasoningPart(rp)
	if !ok {
		t.Fatal("anthropic thinking plaintext must be bridgeable")
	}
	if out.Signature != "" || strings.Contains(string(out.Summary), "sig-secret-3402") {
		t.Fatalf("anthropic signature must never be forwarded: %+v summary=%s", out, out.Summary)
	}
	items := summaryTexts3402(t, out.Summary)
	if len(items) != 1 || items[0]["text"] != "deep thought" {
		t.Fatalf("summary = %v, want exact thinking text", items)
	}
}

func TestBridgePlaintextReasoningPart_WhitespaceAndAbsentUnbridgeable(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"chat whitespace":  {Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "  \n\t "},
		"anthropic absent": {Dialect: aipapi.ReasoningDialectAnthropicThinkingV1},
		"chat summary whitespace only": {
			Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"  "}]`),
			SummaryPresent: true,
		},
	} {
		if out, ok := BridgePlaintextReasoningPart(rp); ok {
			t.Fatalf("%s: whitespace/absent plaintext must be unbridgeable, got %+v", name, out)
		}
	}
}

func TestBridgePlaintextReasoningPart_CarrierOrderSummaryContentText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rp   *aipapi.ReasoningPart
		want string
	}{
		{
			name: "summary wins over content and text",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:           "from-text",
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"from-summary"}]`),
				SummaryPresent: true,
				Content:        jsoncodec.RawMessage(`"from-content"`),
				ContentPresent: true,
			},
			want: "from-summary",
		},
		{
			name: "summary segments joined blank-line, kept verbatim",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectAnthropicThinkingV1,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"a "},{"type":"summary_text","text":"b"}]`),
				SummaryPresent: true,
			},
			want: "a \n\nb",
		},
		{
			name: "empty summary falls through to content string",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:           "from-text",
				Summary:        jsoncodec.RawMessage(`[]`),
				SummaryPresent: true,
				Content:        jsoncodec.RawMessage(`"from-content"`),
				ContentPresent: true,
			},
			want: "from-content",
		},
		{
			name: "empty carriers fall through to text",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:           "from-text",
				Summary:        jsoncodec.RawMessage(`[]`),
				SummaryPresent: true,
				Content:        jsoncodec.RawMessage(`[]`),
				ContentPresent: true,
			},
			want: "from-text",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, ok := BridgePlaintextReasoningPart(tc.rp)
			if !ok {
				t.Fatalf("part must be bridgeable: %+v", tc.rp)
			}
			items := summaryTexts3402(t, out.Summary)
			if len(items) != 1 || items[0]["text"] != tc.want {
				t.Fatalf("summary = %v, want single text %q", items, tc.want)
			}
		})
	}
}

func TestBridgePlaintextReasoningPart_CapsuleOnlyAndForeignDialectsFailClosed(t *testing.T) {
	t.Parallel()
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"opaque only": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Opaque:  jsoncodec.RawMessage(`{"blob":1}`),
		},
		"encrypted only": {
			Dialect:                 aipapi.ReasoningDialectOpenAIChatTextV1,
			EncryptedContent:        jsoncodec.RawMessage(`"enc-3402"`),
			EncryptedContentPresent: true,
		},
		"redacted thinking source": {
			Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
			Text:    "plan",
		},
		"exact source is not plaintext-bridgeable": {
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			ID:             "rs_1",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
		},
	} {
		if out, ok := BridgePlaintextReasoningPart(rp); ok {
			t.Fatalf("%s: must be unbridgeable by the plaintext bridge, got %+v", name, out)
		}
	}
}

func plaintextCall3402(parts ...*aipapi.ReasoningPart) aipapi.Call {
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:   aipapi.ItemKindMessage,
			ID:     "msg-1",
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleAssistant,
		}},
	}
	for _, rp := range parts {
		call.Items[0].Content = append(call.Items[0].Content,
			aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: rp})
	}
	return call
}

func TestBridgePlaintextReasoningCall_StandaloneItemClearsID(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:   aipapi.ItemKindReasoning,
			ID:     "msg-7",
			Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:    "standalone plan",
			}},
		}},
	}
	out, _, err := BridgePlaintextReasoningCall(call)
	if err != nil {
		t.Fatalf("BridgePlaintextReasoningCall: %v", err)
	}
	if out.Items[0].ID != "" {
		t.Fatalf("bridged standalone item must drop the foreign item ID, got %q", out.Items[0].ID)
	}
	rp := out.Items[0].Reasoning.Reasoning
	if rp == nil || rp.ID != "" || rp.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatalf("bridged standalone part = %+v", rp)
	}
	if call.Items[0].ID != "msg-7" {
		t.Fatal("bridge must not mutate the input call")
	}
}

func TestBridgePlaintextReasoningCall_UnbridgeableAndByteCap(t *testing.T) {
	t.Parallel()
	bad := plaintextCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: " ",
	})
	if _, _, err := BridgePlaintextReasoningCall(bad); err == nil {
		t.Fatal("whitespace-only plaintext source must fail the call bridge closed")
	}

	oversize := plaintextCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
		Text:    strings.Repeat("x", aipapi.MaxReasoningBytesPerCall),
	})
	if _, _, err := BridgePlaintextReasoningCall(oversize); err == nil {
		t.Fatal("bridged total exceeding MaxReasoningBytesPerCall must fail closed")
	}
	if got := PlaintextBridgeDialectsForCall(oversize); len(got) != 0 {
		t.Fatalf("oversize bridged call must claim no plaintext dialects, got %v", got)
	}
}

func TestEncodeOutboundRequest_BridgedPartHasNoIDKey(t *testing.T) {
	t.Parallel()
	bridged, ok := BridgePlaintextReasoningPart(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan the fix",
	})
	if !ok {
		t.Fatal("chat part must bridge")
	}
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: bridged},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
			},
		},
	}
	encoded, err := EncodeOutboundRequest(call, OutboundEncodeOptions{Model: "m"})
	if err != nil {
		t.Fatalf("EncodeOutboundRequest: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &top); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		t.Fatal(err)
	}
	if len(input) == 0 {
		t.Fatalf("no input items in %s", encoded)
	}
	first := input[0]
	if _, present := first["id"]; present {
		t.Fatalf("bridged reasoning item must have no id key at all, got %s", first["id"])
	}
	if string(first["type"]) != `"reasoning"` {
		t.Fatalf("type = %s, want reasoning", first["type"])
	}
	var summary []map[string]any
	if err := json.Unmarshal(first["summary"], &summary); err != nil {
		t.Fatalf("summary missing/invalid: %v", err)
	}
	if len(summary) != 1 || summary[0]["type"] != "summary_text" || summary[0]["text"] != "plan the fix" {
		t.Fatalf("summary = %v, want exact bridged text", summary)
	}
	if _, present := first["encrypted_content"]; present {
		t.Fatalf("bridged item must not synthesize encrypted_content: %s", encoded)
	}
}

func TestEncodeOutboundRequest_ExactMintedIDUnchanged(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
					ID:                      "rs_1",
					Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent:          true,
					EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
					EncryptedContentPresent: true,
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
			},
		},
	}
	encoded, err := EncodeOutboundRequest(call, OutboundEncodeOptions{Model: "m"})
	if err != nil {
		t.Fatalf("EncodeOutboundRequest: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &top); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		t.Fatal(err)
	}
	first := input[0]
	if string(first["id"]) != `"rs_1"` || string(first["encrypted_content"]) != `"enc-opaque"` {
		t.Fatalf("exact minted item must keep id and encrypted_content, got %s", first)
	}
	if string(first["summary"]) != `[{"type":"summary_text","text":"plan"}]` {
		t.Fatalf("exact summary must be byte-identical, got %s", first["summary"])
	}
}

func TestBridgePlaintextReasoningPart_ExtractorAlignment(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rp   *aipapi.ReasoningPart
		want string
	}{
		{
			name: "summary segments joined blank-line, whitespace skipped, untyped kept",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"  "},{"type":"summary_text","text":"b"},{"text":"c"}]`),
				SummaryPresent: true,
			},
			want: "a\n\nb\n\nc",
		},
		{
			name: "content refusal segment never counted",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectAnthropicThinkingV1,
				Content:        jsoncodec.RawMessage(`[{"type":"refusal","text":"never"},{"type":"reasoning_text","text":"real"}]`),
				ContentPresent: true,
			},
			want: "real",
		},
		{
			name: "malformed summary falls through to content",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Summary:        jsoncodec.RawMessage(`{broken`),
				SummaryPresent: true,
				Content:        jsoncodec.RawMessage(`"from-content"`),
				ContentPresent: true,
			},
			want: "from-content",
		},
		{
			name: "refusal-only summary falls through to text",
			rp: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:           "from-text",
				Summary:        jsoncodec.RawMessage(`[{"type":"refusal","text":"never"}]`),
				SummaryPresent: true,
			},
			want: "from-text",
		},
		{
			name: "capsule co-presence bridges plaintext only (opaque dropped)",
			rp: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:    "plan",
				Opaque:  jsoncodec.RawMessage(`{"blob":1}`),
			},
			want: "plan",
		},
		{
			name: "capsule co-presence bridges plaintext only (encrypted dropped)",
			rp: &aipapi.ReasoningPart{
				Dialect:                 aipapi.ReasoningDialectAnthropicThinkingV1,
				Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"from-summary"}]`),
				SummaryPresent:          true,
				EncryptedContent:        jsoncodec.RawMessage(`"enc-3402"`),
				EncryptedContentPresent: true,
			},
			want: "from-summary",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, ok := BridgePlaintextReasoningPart(tc.rp)
			if !ok {
				t.Fatalf("part must bridge under slice-1 extractor semantics: %+v", tc.rp)
			}
			if len(out.Opaque) > 0 || out.EncryptedContentPresent || len(out.EncryptedContent) > 0 {
				t.Fatalf("capsule bytes must be dropped, never forwarded: %+v", out)
			}
			items := summaryTexts3402(t, out.Summary)
			if len(items) != 1 || items[0]["text"] != tc.want {
				t.Fatalf("summary = %v, want single text %q", items, tc.want)
			}
		})
	}
}

func TestPlaintextBridge_ToolResultReasoningWithheld(t *testing.T) {
	t.Parallel()
	call := plaintextCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan",
	})
	call.Items = append(call.Items, aipapi.Item{
		Kind:   aipapi.ItemKindToolResult,
		ID:     "tr-1",
		Status: aipapi.ItemStatusCompleted,
		ToolResult: &aipapi.ToolResultItem{
			CallID: "call-1",
			Parts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "tool-hidden plan",
				}},
				{Kind: aipapi.ContentPartText, Text: "output"},
			},
		},
	})
	if got := PlaintextBridgeDialectsForCall(call); len(got) != 0 {
		t.Fatalf("tool-result reasoning must withhold every plaintext claim, got %v", got)
	}
	if _, _, err := BridgePlaintextReasoningCall(call); err == nil {
		t.Fatal("tool-result reasoning must fail the call bridge closed, not convert")
	}

	clean := plaintextCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan",
	})
	clean.Items = append(clean.Items, aipapi.Item{
		Kind:   aipapi.ItemKindToolResult,
		ID:     "tr-2",
		Status: aipapi.ItemStatusCompleted,
		ToolResult: &aipapi.ToolResultItem{
			CallID: "call-2",
			Parts:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "output"}},
		},
	})
	if got := PlaintextBridgeDialectsForCall(clean); len(got) == 0 {
		t.Fatal("embedded plaintext with text-only tool results must still claim")
	}
	if _, _, err := BridgePlaintextReasoningCall(clean); err != nil {
		t.Fatalf("embedded plaintext with text-only tool results must still bridge: %v", err)
	}
}

// Regression (batch F1): tool-result reasoning of any dialect is
// unrepresentable on the pinned profile (the compat backend's
// representability gate rejects the reasoning part kind regardless of
// dialect), so an exact-dialect tool-result part must also fail the
// bridge plan instead of claiming plaintext dialects into a
// mid-attempt encoder failure.
func TestPlaintextBridge_ToolResultExactReasoningWithheld(t *testing.T) {
	t.Parallel()
	toolResult := aipapi.Item{
		Kind: aipapi.ItemKindToolResult, ID: "tr-1", Status: aipapi.ItemStatusCompleted,
		ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_1", Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true}},
			{Kind: aipapi.ContentPartText, Text: "output"},
		}},
	}
	mixed := plaintextCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"})
	mixed.Items = append(mixed.Items, toolResult)
	if got := PlaintextBridgeDialectsForCall(mixed); len(got) != 0 {
		t.Fatalf("exact tool-result reasoning must withhold every plaintext claim, got %v", got)
	}
	if _, _, err := BridgePlaintextReasoningCall(mixed); err == nil {
		t.Fatal("exact tool-result reasoning must fail the call bridge closed, not convert")
	}

	exactOnly := plaintextCall3402()
	exactOnly.Items = append(exactOnly.Items, toolResult)
	if got := PlaintextBridgeDialectsForCall(exactOnly); len(got) != 0 {
		t.Fatalf("exact-only tool-result reasoning must claim no plaintext dialects, got %v", got)
	}
	if _, _, err := BridgePlaintextReasoningCall(exactOnly); err == nil {
		t.Fatal("exact-only tool-result reasoning must fail the call bridge closed")
	}
}

func TestEncodeOutboundRequest_WhitespaceItemIDNeverEmitted(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, ID: "   ", Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
					ID:             "   ",
					Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent: true,
				}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
			},
		},
	}
	encoded, err := EncodeOutboundRequest(call, OutboundEncodeOptions{Model: "m"})
	if err != nil {
		t.Fatalf("EncodeOutboundRequest: %v", err)
	}
	if strings.Contains(string(encoded), `"id":"   "`) {
		t.Fatalf("whitespace-only item ID must never emit: %s", encoded)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &top); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(top["input"], &input); err != nil {
		t.Fatal(err)
	}
	if _, present := input[0]["id"]; present {
		t.Fatalf("whitespace item ID must be treated as absent (no id key), got %s", input[0]["id"])
	}
}

// Mixed calls: exact-dialect parts stay untouched while plaintext parts
// convert, and the report counts match what was rewritten.
func TestBridgePlaintextReasoningCall_MixedExactAndPlaintext(t *testing.T) {
	t.Parallel()
	exact := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		ID:             "rs_1",
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"exact plan"}]`),
		SummaryPresent: true,
	}
	call := plaintextCall3402(&aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "chat plan", Signature: "sig-3402",
	})
	call.Items = append([]aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: exact},
	}}, call.Items...)
	out, report, err := BridgePlaintextReasoningCall(call)
	if err != nil {
		t.Fatalf("mixed call must bridge: %v", err)
	}
	if report.BridgedParts != 1 || report.DroppedCapsuleParts != 1 || report.ClearedItemIDs != 0 {
		t.Fatalf("report = %+v, want bridged=1 dropped=1 cleared=0", report)
	}
	gotExact := out.Items[0].Reasoning.Reasoning
	if gotExact.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 || gotExact.ID != "rs_1" ||
		string(gotExact.Summary) != string(exact.Summary) {
		t.Fatalf("exact part must be untouched, got %+v", gotExact)
	}
	if out.Items[0].ID != "rs_1" {
		t.Fatalf("exact item ID must be untouched, got %q", out.Items[0].ID)
	}
	gotBridged := out.Items[1].Content[0].Reasoning
	if gotBridged.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 || gotBridged.Signature != "" {
		t.Fatalf("plaintext part must be bridged without signature, got %+v", gotBridged)
	}
}

// EncodeItem also serves response/stream/compact output builders, where
// rejecting an ID-less empty-summary reasoning item would abort frontend
// output for a shape the upstream legitimately emitted.
func TestEncodeItem_IDLessEmptySummaryAllowedOnResponsePath(t *testing.T) {
	t.Parallel()
	item := aipapi.Item{
		Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:        jsoncodec.RawMessage(`[]`),
			SummaryPresent: true,
		}},
	}
	if _, err := EncodeItem(item); err != nil {
		t.Fatalf("EncodeItem must not reject ID-less empty-summary items: %v", err)
	}
}

func idLessReasoningCall3402(itemID string, rp *aipapi.ReasoningPart) aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindReasoning, ID: itemID, Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: rp},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
			},
		},
	}
}

// Regression (#3415 review F1): an exact-dialect ID-less reasoning item
// with an empty summary is a legitimate client replay shape (spec requires
// only type+summary) and must encode on the outbound path for any instance,
// opted in or not. Only bridge-synthesized parts could take this shape, and
// the bridge never synthesizes one (whitespace plaintext is unbridgeable).
func TestEncodeOutboundRequest_IDLessEmptySummaryExactItemAllowed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		itemID string
		rp     *aipapi.ReasoningPart
	}{
		"empty array openresponses": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Summary: jsoncodec.RawMessage(`[]`), SummaryPresent: true},
		},
		"empty text segment": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":""}]`), SummaryPresent: true},
		},
		"whitespace text": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"  "}]`), SummaryPresent: true},
		},
		"part ID present, item ID empty": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_1", Summary: jsoncodec.RawMessage(`[]`), SummaryPresent: true},
		},
		"openai responses dialect": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Summary: jsoncodec.RawMessage(`[]`), SummaryPresent: true},
		},
		"openai responses dual-carried opaque": {
			rp: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Summary: jsoncodec.RawMessage(`[]`), SummaryPresent: true, Opaque: jsoncodec.RawMessage(`{"blob":1}`)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := EncodeOutboundRequest(idLessReasoningCall3402(tc.itemID, tc.rp), OutboundEncodeOptions{Model: "m"}); err != nil {
				t.Fatalf("ID-less empty-summary exact item must encode (pre-bridge behaviour): %v", err)
			}
		})
	}
}

// Regression (#3415 review F4): EncodeItem also serves response/stream
// builders, so whitespace-ID normalization belongs to the request seam only.
// The response path must preserve the upstream item ID byte-for-byte.
func TestEncodeItem_WhitespaceReasoningIDPreserved(t *testing.T) {
	t.Parallel()
	item := aipapi.Item{
		Kind: aipapi.ItemKindReasoning, ID: "   ", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent: true,
		}},
	}
	w, err := EncodeItem(item)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}
	if w.ID != "   " {
		t.Fatalf("EncodeItem must preserve upstream whitespace ID on response path, got %q", w.ID)
	}
}

// Regression (#3415 review F3): the declaration predicate and the call bridge
// share one plan, so a dialect set is claimed only when the whole call
// bridges. A bad anthropic part withholds the chat claim too.
func TestPlaintextBridgeDialectsForCall_AllOrNothing(t *testing.T) {
	t.Parallel()
	call := plaintextCall3402(
		&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"},
		&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "  "},
	)
	if got := PlaintextBridgeDialectsForCall(call); len(got) != 0 {
		t.Fatalf("one unbridgeable part must withhold every claim, got %v", got)
	}
}

// Characterization (#3415 review gap): bridging must not mutate the input
// call at any location (standalone item, embedded part).
func TestBridgePlaintextReasoningCall_DoesNotMutateInput(t *testing.T) {
	t.Parallel()
	standalone := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "standalone", Signature: "sig"}
	embedded := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "embedded", Signature: "sig2"}
	call := aipapi.Call{
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindReasoning, ID: "rs-foreign", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: standalone}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: embedded}}},
		},
	}
	out, report, err := BridgePlaintextReasoningCall(call)
	if err != nil {
		t.Fatalf("BridgePlaintextReasoningCall: %v", err)
	}
	if report.BridgedParts != 2 {
		t.Fatalf("report = %+v, want 2 bridged", report)
	}
	if call.Items[0].ID != "rs-foreign" || call.Items[0].Reasoning.Reasoning != standalone || standalone.Signature != "sig" {
		t.Fatal("bridge mutated standalone input")
	}
	if call.Items[1].Content[0].Reasoning != embedded || embedded.Signature != "sig2" {
		t.Fatal("bridge mutated embedded input")
	}
	if out.Items[0].ID != "" || out.Items[1].Content[0].Reasoning.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatalf("bridged clone not converted everywhere: %+v / %+v", out.Items[0], out.Items[1].Content[0].Reasoning)
	}
	// Instructions reasoning is unbridgeable on the pinned profile.
	instrCall := plaintextCall3402(&aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan"})
	instrCall.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "instruction"}}}}}
	if _, _, err := BridgePlaintextReasoningCall(instrCall); err == nil {
		t.Fatal("instructions reasoning must fail the bridge closed")
	}
	if got := PlaintextBridgeDialectsForCall(instrCall); len(got) != 0 {
		t.Fatalf("instructions reasoning must withhold every claim, got %v", got)
	}
}
