package aipapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func mustOpaqueJSON(t *testing.T, raw string) json.RawMessage {
	t.Helper()
	b := json.RawMessage(raw)
	if !json.Valid(b) {
		t.Fatalf("test setup requires valid JSON opaque, got %q", raw)
	}
	return append(json.RawMessage(nil), b...)
}

func reasoningPart(dialect aipapi.ReasoningDialect, text, signature string, opaque json.RawMessage) aipapi.Part {
	var op json.RawMessage
	if len(opaque) > 0 {
		op = append(json.RawMessage(nil), opaque...)
	}
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:   dialect,
			Text:      text,
			Signature: signature,
			Opaque:    op,
		},
	}
}

func assistantReasoningCall(parts ...aipapi.Part) aipapi.Call {
	content := make([]aipapi.ContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case aipapi.PartReasoning:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: part.Reasoning})
		case aipapi.PartText:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text})
		default:
			content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartKind(part.Kind), Text: part.Text, Reasoning: part.Reasoning})
		}
	}
	return aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleAssistant,
			Content: content,
		}},
	}
}

func reasoningContentPart(text string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
}

func requireValidationError(t *testing.T, err error) *aipapi.ValidationError {
	t.Helper()
	if err == nil {
		t.Fatal("expected ValidationError")
	}
	var ve *aipapi.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected ValidationError, got %T (%v)", err, err)
	}
	if strings.Contains(strings.ToLower(ve.Message), "unknown part kind") {
		t.Fatalf("Phase 2.1 must emit a reasoning-specific ValidationError, got %q", ve.Message)
	}
	return ve
}

func TestReasoningPart_assistantOnlyOrdered(t *testing.T) {
	t.Parallel()

	t.Run("accepts_ordered_assistant_reasoning", func(t *testing.T) {
		t.Parallel()
		valid := aipapi.Call{
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}},
				{
					Kind: aipapi.ItemKindMessage,
					Role: aipapi.RoleAssistant,
					Content: []aipapi.ContentPart{
						{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think-1", "", nil).Reasoning},
						{Kind: aipapi.ContentPartText, Text: "mid"},
						{Kind: aipapi.ContentPartReasoning, Reasoning: reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think-2", "", nil).Reasoning},
						{Kind: aipapi.ContentPartText, Text: "answer"},
					},
				},
			},
		}
		if err := valid.Validate(); err != nil {
			t.Fatalf("valid ordered assistant reasoning must Validate: %v", err)
		}
	})

	for _, role := range []aipapi.Role{aipapi.RoleUser, aipapi.RoleSystem, aipapi.RoleTool} {
		t.Run("rejects_"+string(role), func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				Instructions: []aipapi.Message{{
					Role:  role,
					Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "nope", "", nil)},
				}},
				Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}}},
			}
			ve := requireValidationError(t, call.Validate())
			if !strings.Contains(strings.ToLower(ve.Message), "assistant") {
				t.Fatalf("expected assistant-role rejection, field=%q message=%q", ve.Field, ve.Message)
			}
		})
	}
}

func TestReasoningPart_dialectAndPayloadValidation(t *testing.T) {
	t.Parallel()

	t.Run("requires_dialect", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart("", "text", "", nil)).Validate())
		if !strings.Contains(strings.ToLower(ve.Message), "dialect") {
			t.Fatalf("expected dialect rejection, got %q", ve.Message)
		}
	})

	t.Run("requires_at_least_one_payload", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "", "", nil)).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "payload") && (!strings.Contains(msg, "text") || !strings.Contains(msg, "signature")) {
			t.Fatalf("expected empty-payload rejection, got %q", ve.Message)
		}
	})

	t.Run("opaque_must_be_valid_json", func(t *testing.T) {
		t.Parallel()
		invalid := json.RawMessage(`{not-json`)
		if json.Valid(invalid) {
			t.Fatal("test setup: opaque must be invalid JSON")
		}
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(
			aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", invalid,
		)).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "opaque") || !strings.Contains(msg, "json") {
			t.Fatalf("expected opaque JSON rejection, got %q", ve.Message)
		}
	})

	t.Run("reasoning_pointer_required", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, aipapi.Call{
			Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				Role:    aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning}},
			}},
		}.Validate())
		if !strings.Contains(ve.Message, "Reasoning") {
			t.Fatalf("expected nil Reasoning rejection, got %q", ve.Message)
		}
	})

	t.Run("reasoning_field_only_for_reasoning_kind", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, aipapi.Call{
			Instructions: []aipapi.Message{{
				Role: aipapi.RoleAssistant,
				Parts: []aipapi.Part{{
					Kind:      aipapi.PartText,
					Text:      "visible",
					Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "leak"},
				}},
			}},
			Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}}},
		}.Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "reasoning") {
			t.Fatalf("expected cross-kind Reasoning rejection, got %q", ve.Message)
		}
	})

	t.Run("accepts_each_initial_dialect", func(t *testing.T) {
		t.Parallel()
		for _, d := range []aipapi.ReasoningDialect{
			aipapi.ReasoningDialectOpenAIChatTextV1,
			aipapi.ReasoningDialectOpenAIResponsesItemV1,
			aipapi.ReasoningDialectAnthropicThinkingV1,
			aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		} {
			if err := assistantReasoningCall(reasoningPart(d, "x", "", nil)).Validate(); err != nil {
				t.Fatalf("dialect %q: %v", d, err)
			}
		}
	})

	t.Run("accepts_signature_only", func(t *testing.T) {
		t.Parallel()
		if err := assistantReasoningCall(reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "", "sig_only", nil)).Validate(); err != nil {
			t.Fatalf("signature-only reasoning: %v", err)
		}
	})

	t.Run("accepts_opaque_only", func(t *testing.T) {
		t.Parallel()
		opaque := mustOpaqueJSON(t, `{"data":"x"}`)
		if err := assistantReasoningCall(reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", opaque)).Validate(); err != nil {
			t.Fatalf("opaque-only reasoning: %v", err)
		}
	})
}

func TestReasoningPart_byteAndCountLimits(t *testing.T) {
	t.Parallel()
	t.Run("dialect_bytes", func(t *testing.T) {
		t.Parallel()
		d := aipapi.ReasoningDialect(strings.Repeat("d", aipapi.MaxReasoningDialectBytes+1))
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(d, "t", "", nil)).Validate())
		if !strings.Contains(strings.ToLower(ve.Message), "dialect") {
			t.Fatalf("expected dialect size rejection, got %q", ve.Message)
		}
	})

	t.Run("text_bytes", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(
			aipapi.ReasoningDialectOpenAIChatTextV1,
			strings.Repeat("t", aipapi.MaxReasoningTextBytes+1),
			"",
			nil,
		)).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "text") || !strings.Contains(msg, "exceed") {
			t.Fatalf("expected reasoning text size rejection, got %q", ve.Message)
		}
	})

	t.Run("signature_bytes", func(t *testing.T) {
		t.Parallel()
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(
			aipapi.ReasoningDialectAnthropicThinkingV1,
			"",
			strings.Repeat("s", aipapi.MaxReasoningSignatureBytes+1),
			nil,
		)).Validate())
		if !strings.Contains(strings.ToLower(ve.Message), "signature") {
			t.Fatalf("expected signature size rejection, got %q", ve.Message)
		}
	})

	t.Run("opaque_bytes", func(t *testing.T) {
		t.Parallel()
		raw := make(json.RawMessage, aipapi.MaxReasoningOpaqueBytes+1)
		raw[0] = '"'
		for i := 1; i < len(raw)-1; i++ {
			raw[i] = 'x'
		}
		raw[len(raw)-1] = '"'
		if !json.Valid(raw) {
			t.Fatal("test setup: oversized opaque must still be valid JSON")
		}
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(
			aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", raw,
		)).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "opaque") || !strings.Contains(msg, "exceed") {
			t.Fatalf("expected opaque size rejection, got %q", ve.Message)
		}
	})

	t.Run("per_message_part_count_via_reasoning_alias", func(t *testing.T) {
		t.Parallel()
		if aipapi.MaxReasoningPartsPerMessage != aipapi.MaxPartsPerMessage {
			t.Fatalf("MaxReasoningPartsPerMessage must alias MaxPartsPerMessage (no distinct bound approved), got %d vs %d",
				aipapi.MaxReasoningPartsPerMessage, aipapi.MaxPartsPerMessage)
		}
		parts := make([]aipapi.Part, 0, aipapi.MaxReasoningPartsPerMessage+1)
		for range aipapi.MaxReasoningPartsPerMessage + 1 {
			parts = append(parts, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "x", "", nil))
		}
		ve := requireValidationError(t, assistantReasoningCall(parts...).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "at most") || !strings.Contains(msg, "parts") {
			t.Fatalf("expected generic MaxPartsPerMessage envelope rejection (reasoning alias), got %q", ve.Message)
		}
	})

	t.Run("per_call_total_reasoning_bytes", func(t *testing.T) {
		t.Parallel()
		half := aipapi.MaxReasoningBytesPerCall/2 + 1
		ve := requireValidationError(t, assistantReasoningCall(
			reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, strings.Repeat("a", half), "", nil),
			aipapi.TextPart("mid"),
			reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, strings.Repeat("b", half), "", nil),
		).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "reasoning") || !strings.Contains(msg, "exceed") {
			t.Fatalf("expected per-call reasoning byte rejection, got %q", ve.Message)
		}
	})

	t.Run("combined_payload_bytes_count_toward_call_limit", func(t *testing.T) {
		t.Parallel()
		sig := strings.Repeat("s", 100)
		text := strings.Repeat("t", aipapi.MaxReasoningBytesPerCall-50)
		opaque := mustOpaqueJSON(t, `{"x":"`+strings.Repeat("o", 40)+`"}`)
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(
			aipapi.ReasoningDialectAnthropicThinkingV1, text, sig, opaque,
		)).Validate())
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "reasoning") || !strings.Contains(msg, "exceed") {
			t.Fatalf("expected combined reasoning byte rejection, got %q", ve.Message)
		}
	})
}

func TestCloneCall_deepCopiesReasoningOpaque(t *testing.T) {
	t.Parallel()

	opaque := mustOpaqueJSON(t, `{"k":"v"}`)
	orig := assistantReasoningCall(
		reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", opaque),
		aipapi.TextPart("hi"),
	)
	cl := aipapi.CloneCall(orig)
	if cl.Items[0].Content[0].Reasoning == nil {
		t.Fatal("clone lost Reasoning")
	}
	if orig.Items[0].Content[0].Reasoning == cl.Items[0].Content[0].Reasoning {
		t.Fatal("Reasoning pointer must not be shared across CloneCall")
	}
	if &orig.Items[0].Content[0].Reasoning.Opaque[0] == &cl.Items[0].Content[0].Reasoning.Opaque[0] {
		t.Fatal("Opaque backing array must not be shared across CloneCall")
	}
	cl.Items[0].Content[0].Reasoning.Opaque[2] = 'X'
	if bytes.Equal(orig.Items[0].Content[0].Reasoning.Opaque, cl.Items[0].Content[0].Reasoning.Opaque) {
		t.Fatal("mutating clone Opaque must not mutate original")
	}
	if string(orig.Items[0].Content[0].Reasoning.Opaque) != `{"k":"v"}` {
		t.Fatalf("original Opaque mutated: %s", orig.Items[0].Content[0].Reasoning.Opaque)
	}
}

func TestReasoning_equalityViaDeepEqualAndClone(t *testing.T) {
	t.Parallel()

	opaque := mustOpaqueJSON(t, `{"a":1}`)
	left := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "r", "sig", opaque)
	right := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "r", "sig", mustOpaqueJSON(t, `{"a":1}`))
	if !reflect.DeepEqual(left, right) {
		t.Fatal("equivalent reasoning parts must DeepEqual")
	}
	right.Reasoning.Opaque[2] = '9'
	if reflect.DeepEqual(left, right) {
		t.Fatal("distinct Opaque bytes must not DeepEqual")
	}

	orig := assistantReasoningCall(left, aipapi.TextPart("visible"))
	cl := aipapi.CloneCall(orig)
	if !reflect.DeepEqual(orig.Items[0].Content[0].Reasoning.Text, cl.Items[0].Content[0].Reasoning.Text) {
		t.Fatal("clone must preserve reasoning text for equality comparisons")
	}
	cl.Items[0].Content[0].Reasoning.Text = "mutated"
	if orig.Items[0].Content[0].Reasoning.Text != "r" {
		t.Fatal("equality helpers/callers must observe independent Reasoning values after CloneCall")
	}
}

func TestRequiredCapabilities_hardReasoningReplay(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}},
			{
				Kind: aipapi.ItemKindMessage,
				Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "think"}},
					{Kind: aipapi.ContentPartText, Text: "a"},
				},
			},
		},
		Options: aipapi.GenerationOptions{ReasoningEffort: "high"},
	}
	got := aipapi.RequiredCapabilities(call)
	if !slices.Contains(got, aipapi.CapabilityReasoningReplay) {
		t.Fatalf("expected CapabilityReasoningReplay in %v", got)
	}
	if !slices.Contains(got, aipapi.CapabilityReasoning) {
		t.Fatalf("expected soft CapabilityReasoning still derived from effort in %v", got)
	}

	without := aipapi.Call{
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}}},
		Options: aipapi.GenerationOptions{ReasoningEffort: "high"},
	}
	gotWithout := aipapi.RequiredCapabilities(without)
	if slices.Contains(gotWithout, aipapi.CapabilityReasoningReplay) {
		t.Fatalf("CapabilityReasoningReplay must not appear without historical reasoning: %v", gotWithout)
	}
}

func TestNegotiate_reasoningReplayNotSoftDowngradable_characterization(t *testing.T) {
	t.Parallel()

	res := aipapi.Negotiate(
		[]aipapi.Capability{aipapi.CapabilityReasoningReplay, aipapi.CapabilityReasoning},
		aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityReasoning),
	)
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("missing reasoning_replay must hard-reject, got kind=%s missing=%v downgraded=%v", res.Kind, res.Missing, res.Downgraded)
	}
	if !slices.Contains(res.Missing, aipapi.CapabilityReasoningReplay) {
		t.Fatalf("expected reasoning_replay in Missing, got %v", res.Missing)
	}
	if slices.Contains(res.Downgraded, aipapi.CapabilityReasoningReplay) {
		t.Fatalf("reasoning_replay must never appear in Downgraded: %v", res.Downgraded)
	}
	if slices.Contains(res.Downgraded, aipapi.CapabilityReasoning) {
		t.Fatal("soft reasoning must not soft-downgrade when a hard missing capability forces reject")
	}

	_ = aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}}
}

func TestApplyNegotiatedDowngrades_doesNotStripHistoricalReasoning_characterization(t *testing.T) {
	t.Parallel()

	par := true
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "keep-me"}},
				{Kind: aipapi.ContentPartText, Text: "a"},
			},
		}},
		Options: aipapi.GenerationOptions{
			ReasoningEffort:   "high",
			ParallelToolCalls: &par,
		},
	}
	soft := aipapi.Negotiate(
		[]aipapi.Capability{aipapi.CapabilityReasoning, aipapi.CapabilityParallelToolCalls},
		aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
	)
	if soft.Kind != aipapi.NegotiationDowngrade {
		t.Fatalf("precondition soft downgrade: %s", soft.Kind)
	}
	aipapi.ApplyNegotiatedDowngrades(&call, soft)
	if call.Options.ReasoningEffort != "" {
		t.Fatalf("soft reasoning effort should strip: %q", call.Options.ReasoningEffort)
	}
	if call.Items[0].Content[0].Kind != aipapi.ContentPartReasoning || call.Items[0].Content[0].Reasoning == nil || call.Items[0].Content[0].Reasoning.Text != "keep-me" {
		t.Fatalf("historical reasoning parts must survive ApplyNegotiatedDowngrades: %+v", call.Items[0].Content[0])
	}

	call2 := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "keep-2"}},
				{Kind: aipapi.ContentPartText, Text: "a"},
			},
		}},
	}
	aipapi.ApplyNegotiatedDowngrades(&call2, aipapi.NegotiationResult{
		Kind:       aipapi.NegotiationDowngrade,
		Downgraded: []aipapi.Capability{aipapi.CapabilityReasoningReplay},
	})
	if call2.Items[0].Content[0].Reasoning == nil || call2.Items[0].Content[0].Reasoning.Text != "keep-2" {
		t.Fatal("ApplyNegotiatedDowngrades must never strip historical reasoning parts")
	}
}

func TestReasoningFixtures_validate(t *testing.T) {
	t.Parallel()

	type fixtureExpect struct {
		name             string
		reasoningKinds   int
		firstDialect     aipapi.ReasoningDialect
		requireOpaque    bool
		requireSignature bool
	}
	cases := []fixtureExpect{
		{name: "text_reasoning.json", reasoningKinds: 1, firstDialect: aipapi.ReasoningDialectOpenAIChatTextV1},
		{name: "signed_thinking.json", reasoningKinds: 1, firstDialect: aipapi.ReasoningDialectAnthropicThinkingV1, requireSignature: true},
		{name: "redacted_opaque_thinking.json", reasoningKinds: 1, firstDialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1, requireOpaque: true},
		{name: "multiple_blocks.json", reasoningKinds: 2, firstDialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, requireOpaque: true},
		{name: "interleaved_tool_calls.json", reasoningKinds: 3, firstDialect: aipapi.ReasoningDialectAnthropicThinkingV1, requireSignature: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(filepath.Join("testdata", "reasoning", tc.name))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			if !json.Valid(raw) {
				t.Fatal("fixture file must be valid JSON")
			}
			var call aipapi.Call
			if err := json.Unmarshal(raw, &call); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			var reasoningCount int
			var first *aipapi.ReasoningPart
			note := func(rp *aipapi.ReasoningPart) {
				reasoningCount++
				if rp == nil {
					t.Fatal("reasoning kind requires Reasoning payload in fixture")
				}
				if first == nil {
					first = rp
				}
				if rp.Opaque != nil && !json.Valid(rp.Opaque) {
					t.Fatalf("fixture opaque must be valid JSON: %s", rp.Opaque)
				}
			}
			for _, item := range call.Items {
				if item.Kind == aipapi.ItemKindMessage && item.Role == aipapi.RoleAssistant {
					for _, cp := range item.Content {
						if cp.Kind == aipapi.ContentPartReasoning {
							note(cp.Reasoning)
						}
					}
				}
				if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
					note(item.Reasoning.Reasoning)
				}
			}
			if reasoningCount != tc.reasoningKinds {
				t.Fatalf("reasoning parts=%d want %d", reasoningCount, tc.reasoningKinds)
			}
			if first == nil || first.Dialect != tc.firstDialect {
				t.Fatalf("first dialect=%q want %q", first.Dialect, tc.firstDialect)
			}
			if tc.requireSignature && first.Signature == "" {
				t.Fatal("fixture must carry signature")
			}
			if tc.requireOpaque && len(first.Opaque) == 0 {
				t.Fatal("fixture must carry opaque")
			}

			if err := call.Validate(); err != nil {
				t.Fatalf("fixture must Validate once reasoning contracts are implemented: %v", err)
			}
			req := aipapi.RequiredCapabilities(call)
			if !slices.Contains(req, aipapi.CapabilityReasoningReplay) {
				t.Fatalf("fixture must require reasoning_replay, got %v", req)
			}
		})
	}
}

func TestReasoningPart_rejectsUnrelatedFields(t *testing.T) {
	t.Parallel()
	base := aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "t"}
	cases := []struct {
		name string
		part aipapi.Part
	}{
		{name: "text", part: aipapi.Part{Kind: aipapi.PartReasoning, Text: "leak", Reasoning: &base}},
		{name: "image_ref", part: aipapi.Part{Kind: aipapi.PartReasoning, ImageRef: "r", Reasoning: &base}},
		{name: "image_mime", part: aipapi.Part{Kind: aipapi.PartReasoning, ImageMIME: "image/png", Reasoning: &base}},
		{name: "file_ref", part: aipapi.Part{Kind: aipapi.PartReasoning, FileRef: "r", Reasoning: &base}},
		{name: "file_mime", part: aipapi.Part{Kind: aipapi.PartReasoning, FileMIME: "application/pdf", Reasoning: &base}},
		{name: "file_name", part: aipapi.Part{Kind: aipapi.PartReasoning, FileName: "a.pdf", Reasoning: &base}},
		{name: "tool_call_id", part: aipapi.Part{Kind: aipapi.PartReasoning, ToolCallID: "id", Reasoning: &base}},
		{name: "tool_name", part: aipapi.Part{Kind: aipapi.PartReasoning, ToolName: "tool", Reasoning: &base}},
		{name: "content", part: aipapi.Part{Kind: aipapi.PartReasoning, Content: json.RawMessage(`{}`), Reasoning: &base}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ve := requireValidationError(t, aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{tc.part}}},
				Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}}}},
			}.Validate())
			if !strings.Contains(strings.ToLower(ve.Message), "unrelated") {
				t.Fatalf("expected unrelated-field rejection, got %q", ve.Message)
			}
		})
	}
}

func TestReasoningPart_dialectNormalizeAndUnknown(t *testing.T) {
	t.Parallel()

	t.Run("accepts_unknown_normalized_dialect", func(t *testing.T) {
		t.Parallel()
		d := aipapi.ReasoningDialect("vendor.custom.reasoning.v9")
		if aipapi.NormalizeReasoningDialect(d) != d {
			t.Fatalf("precondition: dialect must already be normalized")
		}
		if err := assistantReasoningCall(reasoningPart(d, "x", "", nil)).Validate(); err != nil {
			t.Fatalf("unknown normalized dialect must Validate: %v", err)
		}
	})

	t.Run("rejects_uppercase_dialect", func(t *testing.T) {
		t.Parallel()
		raw := aipapi.ReasoningDialect("OpenAI.Chat.Reasoning_Text.V1")
		normalized := aipapi.NormalizeReasoningDialect(raw)
		if normalized == raw {
			t.Fatal("precondition: uppercase dialect must normalize")
		}
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(raw, "x", "", nil)).Validate())
		if !strings.Contains(strings.ToLower(ve.Message), "normalized") {
			t.Fatalf("expected normalized rejection, got %q (NormalizeReasoningDialect=%q)", ve.Message, normalized)
		}
	})

	t.Run("rejects_whitespace_padded_dialect", func(t *testing.T) {
		t.Parallel()
		raw := aipapi.ReasoningDialect("  " + string(aipapi.ReasoningDialectOpenAIChatTextV1) + "  ")
		normalized := aipapi.NormalizeReasoningDialect(raw)
		if normalized == raw {
			t.Fatal("precondition: padded dialect must normalize")
		}
		ve := requireValidationError(t, assistantReasoningCall(reasoningPart(raw, "x", "", nil)).Validate())
		if !strings.Contains(strings.ToLower(ve.Message), "normalized") {
			t.Fatalf("expected normalized rejection, got %q (NormalizeReasoningDialect=%q)", ve.Message, normalized)
		}
	})
}

func TestReasoningPart_instructionsAssistantOnlyAndOverflowField(t *testing.T) {
	t.Parallel()

	t.Run("accepts_assistant_instructions_reasoning", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{
			Instructions: []aipapi.Message{{
				Role:  aipapi.RoleAssistant,
				Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "instr", "", nil)},
			}},
			Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				Role:    aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}},
			}},
		}
		if err := call.Validate(); err != nil {
			t.Fatalf("assistant instructions reasoning must Validate: %v", err)
		}
	})

	t.Run("rejects_user_instructions_reasoning", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{
			Instructions: []aipapi.Message{{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "nope", "", nil)},
			}},
			Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				Role:    aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}},
			}},
		}
		ve := requireValidationError(t, call.Validate())
		if !strings.HasPrefix(ve.Field, "Instructions[") {
			t.Fatalf("expected Instructions field path, got %q", ve.Field)
		}
		if !strings.Contains(strings.ToLower(ve.Message), "assistant") {
			t.Fatalf("expected assistant-role rejection, got %q", ve.Message)
		}
	})

	t.Run("instructions_only_overflow_reports_instructions_field", func(t *testing.T) {
		t.Parallel()
		fill := strings.Repeat("a", aipapi.MaxReasoningTextBytes)
		parts := make([]aipapi.Part, 0, aipapi.MaxReasoningBytesPerCall/aipapi.MaxReasoningTextBytes+1)
		for range aipapi.MaxReasoningBytesPerCall/aipapi.MaxReasoningTextBytes + 1 {
			parts = append(parts, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, fill, "", nil))
		}
		call := aipapi.Call{
			Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				Role:    aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}},
			}},
			Instructions: []aipapi.Message{{
				Role:  aipapi.RoleAssistant,
				Parts: parts,
			}},
		}
		ve := requireValidationError(t, call.Validate())
		if !strings.HasPrefix(ve.Field, "Instructions[") {
			t.Fatalf("expected Instructions overflow field path, got %q message=%q", ve.Field, ve.Message)
		}
		msg := strings.ToLower(ve.Message)
		if !strings.Contains(msg, "reasoning") || !strings.Contains(msg, "exceed") {
			t.Fatalf("expected reasoning overflow message, got %q", ve.Message)
		}
	})
}

// Claim: the per-call reasoning aggregate is literally 32 MiB
// (32<<20), aligned with the frontends' default request-body cap:
// four per-part-capped (8 MiB) reasoning texts validate, and one
// further byte is rejected naming the literal bound.
// Source: pkg/aipapi/limits.go MaxReasoningBytesPerCall.
// Mutant: revert the aggregate to MaxPartTextBytes (8 MiB) -> the
// exactly-at-bound call is rejected -> FAIL. The symbolic overflow
// tests above derive their sizes from the constant and cannot see
// that regression.
func TestCallValidate_reasoningBytesPerCallLiteralBound(t *testing.T) {
	t.Parallel()
	fill := strings.Repeat("x", 8<<20)
	parts := make([]aipapi.Part, 0, 4)
	for range 4 {
		parts = append(parts, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, fill, "", nil))
	}
	if err := assistantReasoningCall(parts...).Validate(); err != nil {
		t.Fatalf("exactly 32 MiB reasoning payload must validate: %v", err)
	}
	parts = append(parts, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "x", "", nil))
	ve := requireValidationError(t, assistantReasoningCall(parts...).Validate())
	if !strings.Contains(ve.Message, "33554432") {
		t.Fatalf("expected literal 32 MiB bound in rejection, got %q", ve.Message)
	}
}
