package aipapi_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// legacyProjectionBaseline reproduces the derivation the legacy path replaced.
// The pre-optimization code took required capabilities from the legacy call and
// then walked the projected item trajectory, appending the item-level
// requirements it found. Reproducing both sources keeps the oracle faithful
// instead of accepting either source alone.
func legacyProjectionBaseline(t *testing.T, call aipapi.Call) aipapi.ProtocolRequirements {
	t.Helper()
	target := aipapi.OrderedItemProjectionTargetFromCaps(aipapi.NewBackendCaps(
		aipapi.CapabilityOrderedItems,
		aipapi.CapabilityOpaqueExtensions,
	))
	// Declare every call extension the fixture carries, so the projection
	// reproduces requirement derivation instead of rejecting the fixture first.
	for _, key := range slices.Sorted(maps.Keys(call.Extensions)) {
		target.SupportedExtensions = append(target.SupportedExtensions, aipapi.ExtensionRequirement{
			Namespace: "call", Type: key,
		})
	}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, target)
	if err != nil {
		t.Fatalf("project legacy call: %v", err)
	}
	projected := call
	projected.Items = items
	projected.Messages = nil
	projected.Instructions = nil
	if !projected.HasItemAuthority() {
		t.Fatal("projection must yield item authority")
	}
	itemReq := aipapi.DeriveProtocolRequirements(projected)
	// Capabilities the item walk contributed on top of the shape-derived set.
	projectedShape := aipapi.RequiredCapabilities(projected)
	loopCaps := slices.DeleteFunc(slices.Clone(itemReq.Capabilities), func(c aipapi.Capability) bool {
		return slices.Contains(projectedShape, c)
	})
	union := append(slices.Clone(aipapi.RequiredCapabilities(call)), loopCaps...)
	return aipapi.NormalizeProtocolRequirements(aipapi.ProtocolRequirements{
		Capabilities:       union,
		ItemDialects:       itemReq.ItemDialects,
		ReasoningDialects:  itemReq.ReasoningDialects,
		CompactionDialects: itemReq.CompactionDialects,
		ExtensionTypes:     itemReq.ExtensionTypes,
	})
}

// legacyShapeCases builds legacy calls spanning the part kinds that can carry a
// requirement plus kinds that carry none, in both message channels.
func legacyShapeCases() []struct {
	name string
	call aipapi.Call
} {
	reasoning := func(dialect aipapi.ReasoningDialect) aipapi.Part {
		return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: dialect, Text: "plan"}}
	}
	build := func(instructions, messages []aipapi.Message) aipapi.Call {
		return aipapi.Call{
			Invocation:   aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
			Instructions: instructions,
			Messages:     messages,
			Tools:        []aipapi.ToolDef{{Name: "shell"}},
			Extensions:   map[string]json.RawMessage{"call.extra": json.RawMessage("1")},
		}
	}
	msg := func(role aipapi.Role, parts ...aipapi.Part) aipapi.Message {
		return aipapi.Message{Role: role, Parts: parts}
	}
	return []struct {
		name string
		call aipapi.Call
	}{
		{name: "text only", call: build(nil, []aipapi.Message{msg(aipapi.RoleUser, aipapi.TextPart("hello"))})},
		{name: "reasoning dialect in messages", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleUser, aipapi.TextPart("hello")),
			msg(aipapi.RoleAssistant, reasoning("anthropic"), aipapi.TextPart("answer")),
		})},
		{name: "reasoning dialect in instructions", call: build(
			[]aipapi.Message{msg(aipapi.RoleAssistant, reasoning("openai"))},
			[]aipapi.Message{msg(aipapi.RoleUser, aipapi.TextPart("hello"))},
		)},
		{name: "repeated reasoning dialect", call: build(nil, []aipapi.Message{
			msg(aipapi.RoleAssistant, reasoning("openai"), reasoning("openai"), reasoning("anthropic")),
		})},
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
		})},
		{name: "tool result part", call: build(nil, []aipapi.Message{{
			Role:  aipapi.RoleTool,
			Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, Text: "ok", ToolCallID: "call_1"}},
		}})},
		{name: "large history", call: build(nil, legacyHistory(60, 8, 1).Messages)},
	}
}

// TestDeriveProtocolRequirements_LegacyWalkMatchesProjection pins the optimized
// legacy walk against the item-projection derivation it replaces.
func TestDeriveProtocolRequirements_LegacyWalkMatchesProjection(t *testing.T) {
	t.Parallel()
	for _, tc := range legacyShapeCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.call.HasItemAuthority() {
				t.Fatal("fixture must stay legacy (no item authority)")
			}
			want := legacyProjectionBaseline(t, tc.call)
			got := aipapi.DeriveProtocolRequirements(tc.call)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("legacy walk diverged from projection: got %+v want %+v", got, want)
			}
			if slices.Contains(got.Capabilities, aipapi.CapabilityOrderedItems) {
				t.Fatalf("legacy call must not require ordered items: %+v", got.Capabilities)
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

// TestDeriveProtocolRequirements_LegacyWalkKeepsCallLevelRequirements proves the
// legacy fast path still derives the call-level requirements that the item walk
// contributed after its loop.
func TestDeriveProtocolRequirements_LegacyWalkKeepsCallLevelRequirements(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		Messages:   []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
		Extensions: map[string]json.RawMessage{"call.extra": json.RawMessage("1")},
		SemanticExtensions: []aipapi.SemanticExtension{
			{Namespace: "vendor", Type: "trace"},
		},
	}
	got := aipapi.DeriveProtocolRequirements(call)
	if !slices.Contains(got.Capabilities, aipapi.CapabilityOpaqueExtensions) {
		t.Fatalf("legacy walk dropped opaque extensions: %+v", got.Capabilities)
	}
	var types []string
	for _, ext := range got.ExtensionTypes {
		types = append(types, ext.Namespace+"/"+ext.Type)
	}
	if want := []string{"call/call.extra", "vendor/trace"}; !slices.Equal(types, want) {
		t.Fatalf("extension requirements = %v, want %v", types, want)
	}
}

func TestDeriveProtocolRequirements_LegacyWalkDoesNotProjectTrajectory(t *testing.T) {
	narrow := legacyHistory(100, 1, 1)
	wide := legacyHistory(100, 20, 1)
	narrowBytes := legacyDerivationBytesPerRun(narrow)
	wideBytes := legacyDerivationBytesPerRun(wide)
	// Allow a small margin for unrelated runtime allocations in TotalAlloc.
	const slack = 1024
	if wideBytes > narrowBytes+slack {
		t.Fatalf("derivation cost still follows total parts: 1 part=%d B/op, 20 parts=%d B/op",
			narrowBytes, wideBytes)
	}
}

func legacyDerivationBytesPerRun(call aipapi.Call) uint64 {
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

// legacyHistory builds a legacy call with reasoningParts reasoning parts per
// message and the remainder text parts, mirroring a coding-agent history.
func legacyHistory(messages, parts, reasoningParts int) aipapi.Call {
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
			// Reasoning parts are only legal on assistant messages.
			role = aipapi.RoleAssistant
		}
		msgs = append(msgs, aipapi.Message{Role: role, Parts: p})
	}
	return aipapi.Call{Messages: msgs}
}

func dialectsOf(reqs []aipapi.DialectRequirement) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.Dialect)
	}
	return out
}

// BenchmarkDeriveProtocolRequirementsLegacy measures attempt-admission derivation
// on a legacy call, where the item projection was pure overhead.
func BenchmarkDeriveProtocolRequirementsLegacy(b *testing.B) {
	for _, shape := range []struct{ messages, parts int }{{20, 4}, {100, 20}} {
		b.Run(fmt.Sprintf("%dx%d", shape.messages, shape.parts), func(b *testing.B) {
			call := legacyHistory(shape.messages, shape.parts, 1)
			b.ReportAllocs()
			for b.Loop() {
				_ = aipapi.DeriveProtocolRequirements(call)
			}
		})
	}
}
