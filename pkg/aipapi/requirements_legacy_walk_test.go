package aipapi_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestDeriveProtocolRequirements_ItemShapes pins reasoning-dialect derivation
// across instruction and item channels for the part kinds that can carry a
// requirement plus kinds that carry none.
func TestDeriveProtocolRequirements_ItemShapes(t *testing.T) {
	t.Parallel()
	reasoning := func(dialect aipapi.ReasoningDialect) aipapi.Part {
		return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: dialect, Text: "plan"}}
	}
	build := func(instructions, messages []aipapi.Message) aipapi.Call {
		call := envelopeCall(t, instructions, messages)
		call.Invocation = aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}
		call.Tools = []aipapi.ToolDef{{Name: "shell"}}
		call.Extensions = map[string]json.RawMessage{"call.extra": json.RawMessage("1")}
		return call
	}
	msg := func(role aipapi.Role, parts ...aipapi.Part) aipapi.Message {
		return aipapi.Message{Role: role, Parts: parts}
	}
	cases := []struct {
		name string
		call aipapi.Call
		want []string
	}{
		{name: "text only", call: build(nil, []aipapi.Message{msg(aipapi.RoleUser, aipapi.TextPart("hello"))})},
		{name: "reasoning dialect in messages", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleUser, aipapi.TextPart("hello")),
			msg(aipapi.RoleAssistant, reasoning("anthropic"), aipapi.TextPart("answer")),
		}), want: []string{"anthropic"}},
		{name: "reasoning dialect in instructions", call: build(
			[]aipapi.Message{msg(aipapi.RoleAssistant, reasoning("openai"))},
			[]aipapi.Message{msg(aipapi.RoleUser, aipapi.TextPart("hello"))},
		), want: []string{"openai"}},
		{name: "repeated reasoning dialect", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleAssistant, reasoning("openai"), reasoning("openai"), reasoning("anthropic")),
		}), want: []string{"anthropic", "openai"}},
		{name: "non-reasoning part kinds", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleAssistant,
				aipapi.Part{Kind: aipapi.PartRefusal, Text: "no"},
				aipapi.FilePart("file_1", "application/pdf", "a.pdf"),
				aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: "img_1", ImageMIME: "image/png"},
			),
		})},
		{name: "reasoning with exact responses fields", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleAssistant, aipapi.Part{
				Kind: aipapi.PartReasoning,
				Reasoning: &aipapi.ReasoningPart{
					Dialect: "openai", Text: "plan",
					Content: json.RawMessage(`[{"type":"text","text":"plan"}]`), ContentPresent: true,
				},
			}),
		}), want: []string{"openai"}},
		{name: "tool result part", call: build(nil, []aipapi.Message{{
			Role:  aipapi.RoleTool,
			Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, Text: "ok", ToolCallID: "call_1"}},
		}})},
		{name: "large history", call: build(nil, itemHistory(60, 8, 1)), want: []string{"anthropic"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !tc.call.HasItemAuthority() {
				t.Fatal("fixture must carry item authority")
			}
			got := aipapi.DeriveProtocolRequirements(tc.call)
			if want := tc.want; want != nil {
				if !reflect.DeepEqual(dialectsOf(got.ReasoningDialects), want) {
					t.Fatalf("reasoning dialects = %v, want %v", dialectsOf(got.ReasoningDialects), want)
				}
			} else if len(got.ReasoningDialects) != 0 {
				t.Fatalf("unexpected reasoning dialects: %+v", got.ReasoningDialects)
			}
			if !slices.Contains(got.Capabilities, aipapi.CapabilityOrderedItems) {
				t.Fatalf("item call must require ordered items: %+v", got.Capabilities)
			}
			if again := aipapi.DeriveProtocolRequirements(tc.call); !reflect.DeepEqual(again, got) {
				t.Fatalf("derivation is not stable: %+v vs %+v", again, got)
			}
		})
	}
}

// TestDeriveProtocolRequirements_ItemAuthorityUnchanged proves the item walk is
// untouched: an item-authority call still derives ordered items and item-level
// dialects.
func TestDeriveProtocolRequirements_ItemAuthorityUnchanged(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: "openai", Text: "plan"}}},
		},
	}
	got := aipapi.DeriveProtocolRequirements(call)
	if !slices.Contains(got.Capabilities, aipapi.CapabilityOrderedItems) {
		t.Fatalf("item authority must require ordered items: %+v", got.Capabilities)
	}
	if want := []string{"openai"}; !reflect.DeepEqual(dialectsOf(got.ReasoningDialects), want) {
		t.Fatalf("reasoning dialects = %v, want %v", dialectsOf(got.ReasoningDialects), want)
	}
}

func TestDeriveProtocolRequirements_NormalizesAndDeduplicatesRepeatedRequirements(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: " acme ", Type: " ACME:Widget ", Implementor: "ACME"}},
			{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: "acme", Type: "acme:widget", Implementor: "acme"}},
			{Kind: aipapi.ItemKindCompaction, Compaction: &aipapi.CompactionItem{Dialect: " OpenAI-Compact ", Implementor: "OpenAI"}},
			{Kind: aipapi.ItemKindCompaction, Compaction: &aipapi.CompactionItem{Dialect: "openai-compact", Implementor: "openai"}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Namespace: "acme", Type: "ACME:Widget", Implementor: "ACME"}},
				{Kind: aipapi.ContentPartAnnotation},
				{Kind: aipapi.ContentPartAnnotation},
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: " Thinking "}},
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "thinking"}},
			}},
		},
	}
	got := aipapi.DeriveProtocolRequirements(call)
	want := aipapi.ProtocolRequirements{
		Capabilities: []aipapi.Capability{
			aipapi.CapabilityAnnotations,
			aipapi.CapabilityCompaction,
			aipapi.CapabilityOpaqueExtensions,
			aipapi.CapabilityOrderedItems,
			aipapi.CapabilityReasoningReplay,
		},
		ItemDialects: []aipapi.DialectRequirement{
			{Kind: "item", Dialect: "acme:widget", Implementor: "acme"},
			{Kind: "item", Dialect: "openai-compact", Implementor: "openai"},
		},
		ReasoningDialects:  []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: "thinking"}},
		CompactionDialects: []aipapi.DialectRequirement{{Kind: "compaction", Dialect: "openai-compact", Implementor: "openai"}},
		ExtensionTypes:     []aipapi.ExtensionRequirement{{Namespace: "acme", Type: "acme:widget", Implementor: "acme"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("derived requirements = %+v, want %+v", got, want)
	}
}

func TestDeriveProtocolRequirements_EmptyExtensionKeyKeepsEmptyRequirementSlice(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
		Extensions: map[string]json.RawMessage{"": json.RawMessage(`1`)},
	}
	if err := call.Validate(); err != nil {
		t.Fatalf("fixture must be valid: %v", err)
	}
	got := aipapi.DeriveProtocolRequirements(call)
	if got.ExtensionTypes == nil || len(got.ExtensionTypes) != 0 {
		t.Fatalf("extension requirements = %#v, want non-nil empty slice", got.ExtensionTypes)
	}
}

func TestNormalizeProtocolRequirements_NormalizesAndDeduplicatesEntries(t *testing.T) {
	t.Parallel()
	got := aipapi.NormalizeProtocolRequirements(aipapi.ProtocolRequirements{
		Capabilities: []aipapi.Capability{aipapi.CapabilityTools, "", aipapi.CapabilityStreaming, aipapi.CapabilityTools},
		ItemDialects: []aipapi.DialectRequirement{
			{Kind: " ITEM ", Dialect: " Custom-Dialect ", Implementor: " Vendor "},
			{Kind: "item", Dialect: "custom-dialect", Implementor: "vendor"},
			{Kind: "", Dialect: "ignored"},
		},
		ReasoningDialects: []aipapi.DialectRequirement{
			{Kind: "reasoning", Dialect: " Thinking "},
			{Kind: "reasoning", Dialect: "thinking"},
		},
		CompactionDialects: []aipapi.DialectRequirement{
			{Kind: "compaction", Dialect: " OpenAI-Compact ", Implementor: " OpenAI "},
			{Kind: "compaction", Dialect: "openai-compact", Implementor: "openai"},
		},
		ExtensionTypes: []aipapi.ExtensionRequirement{
			{Namespace: " acme ", Type: " ACME:Widget ", Implementor: " ACME "},
			{Namespace: "acme", Type: "acme:widget", Implementor: "acme"},
			{Namespace: "", Type: "ignored"},
		},
	})
	want := aipapi.ProtocolRequirements{
		Capabilities:       []aipapi.Capability{aipapi.CapabilityStreaming, aipapi.CapabilityTools},
		ItemDialects:       []aipapi.DialectRequirement{{Kind: "item", Dialect: "custom-dialect", Implementor: "vendor"}},
		ReasoningDialects:  []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: "thinking"}},
		CompactionDialects: []aipapi.DialectRequirement{{Kind: "compaction", Dialect: "openai-compact", Implementor: "openai"}},
		ExtensionTypes:     []aipapi.ExtensionRequirement{{Namespace: "acme", Type: "acme:widget", Implementor: "acme"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized requirements = %+v, want %+v", got, want)
	}
}

func TestDeriveProtocolRequirements_KeepsCallLevelRequirements(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
		Extensions: map[string]json.RawMessage{"call.extra": json.RawMessage("1")},
		SemanticExtensions: []aipapi.SemanticExtension{
			{Namespace: "vendor", Type: "trace"},
		},
	}
	got := aipapi.DeriveProtocolRequirements(call)
	if !slices.Contains(got.Capabilities, aipapi.CapabilityOpaqueExtensions) {
		t.Fatalf("derivation dropped opaque extensions: %+v", got.Capabilities)
	}
	var types []string
	for _, ext := range got.ExtensionTypes {
		types = append(types, ext.Namespace+"/"+ext.Type)
	}
	if want := []string{"call/call.extra", "vendor/trace"}; !slices.Equal(types, want) {
		t.Fatalf("extension requirements = %v, want %v", types, want)
	}
}

func TestDeriveProtocolRequirements_DoesNotProjectTrajectory(t *testing.T) {
	narrow := itemHistoryCall(100, 1, 1)
	wide := itemHistoryCall(100, 20, 1)
	narrowBytes := derivationBytesPerRun(narrow)
	wideBytes := derivationBytesPerRun(wide)
	const slack = 1024
	if wideBytes > narrowBytes+slack {
		t.Fatalf("derivation cost still follows total parts: 1 part=%d B/op, 20 parts=%d B/op",
			narrowBytes, wideBytes)
	}
}

func derivationBytesPerRun(call aipapi.Call) uint64 {
	const runs = 100
	aipapi.DeriveProtocolRequirements(call)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		aipapi.DeriveProtocolRequirements(call)
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}

// itemHistory builds messages with reasoningParts reasoning parts per
// message and the remainder text parts, mirroring a coding-agent history.
func itemHistory(messages, parts, reasoningParts int) []aipapi.Message {
	msgs := make([]aipapi.Message, 0, messages)
	for range messages {
		p := make([]aipapi.Part, 0, parts)
		for i := range parts {
			if i < reasoningParts {
				p = append(p, aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "anthropic", Text: "thinking"}})
				continue
			}
			p = append(p, aipapi.TextPart("history part with representative payload text"))
		}
		role := aipapi.RoleUser
		if reasoningParts > 0 {
			role = aipapi.RoleAssistant
		}
		msgs = append(msgs, aipapi.Message{Role: role, Parts: p})
	}
	return msgs
}

func itemHistoryCall(messages, parts, reasoningParts int) aipapi.Call {
	var items []aipapi.Item
	for _, msg := range itemHistory(messages, parts, reasoningParts) {
		content := make([]aipapi.ContentPart, 0, len(msg.Parts))
		for _, p := range msg.Parts {
			if p.Kind == aipapi.PartReasoning {
				content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: p.Reasoning})
			} else {
				content = append(content, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
			}
		}
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: msg.Role, Content: content})
	}
	return aipapi.Call{Items: items}
}

func dialectsOf(reqs []aipapi.DialectRequirement) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.Dialect)
	}
	return out
}

// BenchmarkDeriveProtocolRequirementsDedupHeavy measures derivation when
// hundreds of items repeat the same extension, compaction, and content
// part requirements.
func BenchmarkDeriveProtocolRequirementsDedupHeavy(b *testing.B) {
	ext := &aipapi.OpaqueExtension{Namespace: "acme", Type: "acme:widget", Implementor: "acme"}
	compaction := &aipapi.CompactionItem{Dialect: "openai-compact", Implementor: "openai"}
	call := aipapi.Call{}
	for range 100 {
		call.Items = append(call.Items,
			aipapi.Item{Kind: aipapi.ItemKindExtension, Extension: ext},
			aipapi.Item{Kind: aipapi.ItemKindCompaction, Compaction: compaction},
			aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Namespace: "acme", Type: "acme:widget", Implementor: "acme"}},
				{Kind: aipapi.ContentPartAnnotation},
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "thinking"}},
			}},
		)
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = aipapi.DeriveProtocolRequirements(call)
	}
}

// BenchmarkDeriveProtocolRequirementsDistinctRequirements measures derivation
// when every item contributes a distinct extension type or compaction dialect.
func BenchmarkDeriveProtocolRequirementsDistinctRequirements(b *testing.B) {
	b.Run("extensions", func(b *testing.B) {
		const n = 300
		items := make([]aipapi.Item, 0, n)
		for i := range n {
			items = append(items, aipapi.Item{
				Kind:      aipapi.ItemKindExtension,
				Extension: &aipapi.OpaqueExtension{Namespace: "acme", Type: fmt.Sprintf("acme:ext%03d", i), Implementor: "acme"},
			})
		}
		call := aipapi.Call{Items: items}
		b.ReportAllocs()
		for b.Loop() {
			_ = aipapi.DeriveProtocolRequirements(call)
		}
	})
	b.Run("compactions", func(b *testing.B) {
		const n = 300
		items := make([]aipapi.Item, 0, n)
		for i := range n {
			items = append(items, aipapi.Item{
				Kind:       aipapi.ItemKindCompaction,
				Compaction: &aipapi.CompactionItem{Dialect: fmt.Sprintf("compact-%03d", i), Implementor: "vendor"},
			})
		}
		call := aipapi.Call{Items: items}
		b.ReportAllocs()
		for b.Loop() {
			_ = aipapi.DeriveProtocolRequirements(call)
		}
	})
}

// BenchmarkDeriveProtocolRequirementsWithInstructions measures derivation
// when legacy Instructions must be projected into items first.
func BenchmarkDeriveProtocolRequirementsWithInstructions(b *testing.B) {
	call := itemHistoryCall(100, 4, 1)
	for range 20 {
		call.Instructions = append(call.Instructions, aipapi.Message{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "system instruction payload"}},
		})
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = aipapi.DeriveProtocolRequirements(call)
	}
}

// BenchmarkDeriveProtocolRequirementsItemHistory measures attempt-admission derivation
// on an item-authority call.
func BenchmarkDeriveProtocolRequirementsItemHistory(b *testing.B) {
	for _, shape := range []struct{ messages, parts int }{{20, 4}, {100, 20}} {
		b.Run(fmt.Sprintf("%dx%d", shape.messages, shape.parts), func(b *testing.B) {
			call := itemHistoryCall(shape.messages, shape.parts, 1)
			b.ReportAllocs()
			for b.Loop() {
				_ = aipapi.DeriveProtocolRequirements(call)
			}
		})
	}
}
