package aipapi_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedCacheAnchor_MatchesWholeBlock(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("x", 64*1024)
	anchor := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTLDefault, prefix+"original")
	if anchor.MatchesContent(prefix + "replacement") {
		t.Fatal("anchor matched a different block sharing the first 64 KiB")
	}
}

func TestOrderedCacheBreakpoints_EnvelopeCoordinates(t *testing.T) {
	call := envelopeCall(t,
		[]aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("same"), aipapi.TextPart("same")}}},
		[]aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("same")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				aipapi.TextPart("before"),
				{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "lookup", Content: json.RawMessage("{}")},
				aipapi.TextPart("same"), aipapi.TextPart("same"),
			}},
		})
	call.Tools = []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	anchors := []aipapi.OrderedCacheAnchor{
		mustOrderedAnchor(t, "tool", 0, 0, aipapi.AutomaticCacheTTL1h, "lookup"),
		mustOrderedAnchor(t, "system", 0, 1, aipapi.AutomaticCacheTTL1h, "same"),
		mustOrderedAnchor(t, "message", 1, 3, aipapi.AutomaticCacheTTL5m, "same"),
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints(anchors)
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement(), aipapi.AutomaticCacheControlRequirement()}
	ordered, err := aipapi.AdaptCallForCandidate(call, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := ordered.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(ordered); err != nil {
		t.Fatalf("complete envelope: %v", err)
	}
	if err := aipapi.ValidateOrderedCacheBreakpoints(ordered); err != nil {
		t.Fatalf("layout: %v", err)
	}
	got, _, _ := ordered.OrderedCacheBreakpoints()
	for i := range anchors {
		if got[i] != anchors[i] {
			t.Fatal("carrier coordinates or digest changed")
		}
	}
	for i := range ordered.Items {
		ordered.Items[i].MessageEnvelope = nil
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(ordered); err == nil {
		t.Fatal("unmarked items acquired legacy coordinates")
	}
	toolExt, err := aipapi.NewOrderedCacheBreakpoints(anchors[:1])
	if err != nil {
		t.Fatal(err)
	}
	ordered.SemanticExtensions = []aipapi.SemanticExtension{toolExt}
	if err := aipapi.ResolveOrderedCacheBreakpoints(ordered); err != nil {
		t.Fatalf("independent tool marker: %v", err)
	}
}

func TestRestoreOrderedCacheBreakpointDigests_OriginalCoordinates(t *testing.T) {
	for _, authority := range []string{"ordered", "unmarked"} {
		t.Run(authority, func(t *testing.T) {
			call := envelopeCall(t,
				[]aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("restored system")}}},
				[]aipapi.Message{
					{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("prior")}},
					{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
						aipapi.TextPart("before"),
						{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "lookup", Content: json.RawMessage("{}")},
						aipapi.TextPart("restored message <é>\n"),
					}},
				})
			call.Tools = []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
			anchors := []aipapi.OrderedCacheAnchor{
				mustOrderedAnchor(t, "tool", 0, 0, aipapi.AutomaticCacheTTL1h, "lookup"),
				mustOrderedAnchor(t, "system", 0, 0, aipapi.AutomaticCacheTTL5m, "restored system"),
				mustOrderedAnchor(t, "message", 1, 2, aipapi.AutomaticCacheTTLDefault, "restored message <é>\n"),
			}
			wantExtension, err := aipapi.NewOrderedCacheBreakpoints(anchors)
			if err != nil {
				t.Fatal(err)
			}
			for i := range anchors {
				anchors[i].Digest = mustOrderedAnchor(t, string(anchors[i].Scope), anchors[i].Index, anchors[i].PartIndex, anchors[i].TTL, "placeholder").Digest
			}
			placeholderExtension, err := aipapi.NewOrderedCacheBreakpoints(anchors)
			if err != nil {
				t.Fatal(err)
			}
			call.SemanticExtensions = []aipapi.SemanticExtension{placeholderExtension}
			if len(call.Items) != 4 {
				t.Fatal("expected Items history with expanded original message")
			}
			if authority == "unmarked" {
				for i := range call.Items {
					call.Items[i].MessageEnvelope = nil
				}
			}
			want := aipapi.CloneCall(call)
			err = aipapi.RestoreOrderedCacheBreakpointDigests(&call)
			if authority == "unmarked" {
				if err == nil {
					t.Fatal("unmarked items acquired original message coordinates")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want.SemanticExtensions = []aipapi.SemanticExtension{wantExtension}
				if err := aipapi.ResolveOrderedCacheBreakpoints(call); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(call, want) {
				t.Fatal("restoration changed more than the expected digest bytes")
			}
		})
	}
}

func TestOrderedCacheBreakpoints_AutomaticUsesOrderedFinalContent(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		call := aipapi.Call{
			Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "last"}}}},
			Tools: []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage("{}")}},
		}
		if grouped {
			call.Items[0].MessageEnvelope = &aipapi.MessageEnvelope{GroupID: "original", Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleUser}
		}
		auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
		if err != nil {
			t.Fatal(err)
		}
		ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{mustOrderedAnchor(t, "tool", 0, 0, aipapi.AutomaticCacheTTL1h, "lookup")})
		if err != nil {
			t.Fatal(err)
		}
		call.SemanticExtensions = []aipapi.SemanticExtension{auto, ext}
		if err := aipapi.ValidateOrderedCacheBreakpoints(call); err != nil {
			t.Fatalf("grouped=%t: automatic marker belongs on final input, not tool: %v", grouped, err)
		}
	}
}

func TestOrderedCacheBreakpoints_CoordinateViewDoesNotGrantReplaySupport(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
		MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "original", Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleAssistant},
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think", Signature: "signed"}},
			{Kind: aipapi.ContentPartText, Text: "marked"},
		},
	}}}
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{mustOrderedAnchor(t, "message", 0, 1, aipapi.AutomaticCacheTTL5m, "marked")})
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	if err := aipapi.ValidateOrderedCacheBreakpoints(call); err != nil {
		t.Fatal(err)
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(call); err != nil {
		t.Fatal(err)
	}
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement()}
	if _, err := aipapi.AdaptCallForCandidate(call, target); err == nil {
		t.Fatal("coordinate inspection granted unsupported candidate replay")
	}
}

func TestOrderedCacheBreakpoints_DuplicateMutationCannotInheritSlot(t *testing.T) {
	for _, scope := range []string{"system", "message", "tool"} {
		t.Run(scope, func(t *testing.T) {
			call := orderedCall()
			duplicate := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("same"), aipapi.TextPart("same")}}
			content := "same"
			switch scope {
			case "system":
				duplicate.Role = aipapi.RoleSystem
				call.Instructions = []aipapi.Message{duplicate}
			case "message":
				call.Items = []aipapi.Item{{
					Kind: aipapi.ItemKindMessage, Role: duplicate.Role,
					MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "duplicate", Count: 1, Origin: aipapi.MessageOriginMessages, Role: duplicate.Role},
					Content:         []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same"}, {Kind: aipapi.ContentPartText, Text: "same"}},
				}}
			case "tool":
				call.Tools = []aipapi.ToolDef{{Name: "same"}, {Name: "same"}}
			}
			anchor := mustOrderedAnchor(t, scope, 0, 0, aipapi.AutomaticCacheTTLDefault, content)
			ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
			if err != nil {
				t.Fatal(err)
			}
			call.SemanticExtensions = []aipapi.SemanticExtension{ext}
			if err := aipapi.ResolveOrderedCacheBreakpointsAfterMutation(call, call); err != nil {
				t.Fatalf("unchanged duplicates: %v", err)
			}
			changed := aipapi.CloneCall(call)
			switch scope {
			case "system":
				changed.Instructions[0].Parts = changed.Instructions[0].Parts[1:]
			case "message":
				changed.Items[0].Content = changed.Items[0].Content[1:]
			case "tool":
				changed.Tools = changed.Tools[1:]
			}
			if err := aipapi.ResolveOrderedCacheBreakpoints(changed); err != nil {
				t.Fatalf("fixture no longer reproduces equal-slot ambiguity: %v", err)
			}
			if err := aipapi.ResolveOrderedCacheBreakpointsAfterMutation(call, changed); err == nil {
				t.Fatal("removed occurrence rebound marker to equal successor")
			}
		})
	}
}

func orderedCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "ordered-call", Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleUser},
			Content:         []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
	}
}

func mustOrderedAnchor(t *testing.T, scope string, index, part int, ttl aipapi.AutomaticCacheTTL, content string) aipapi.OrderedCacheAnchor {
	t.Helper()
	anchor, err := aipapi.NewOrderedCacheAnchor(scope, index, part, ttl, content)
	if err != nil {
		t.Fatal(err)
	}
	return anchor
}

func TestOrderedCacheBreakpoints_RoundTripClosedTTLs(t *testing.T) {
	t.Parallel()
	for _, ttl := range []aipapi.AutomaticCacheTTL{
		aipapi.AutomaticCacheTTLDefault,
		aipapi.AutomaticCacheTTL5m,
		aipapi.AutomaticCacheTTL1h,
	} {
		t.Run(string(ttl), func(t *testing.T) {
			anchor := mustOrderedAnchor(t, "message", 0, 0, ttl, "hello")
			ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
			if err != nil {
				t.Fatal(err)
			}
			call := orderedCall()
			call.SemanticExtensions = []aipapi.SemanticExtension{ext}
			got, present, err := call.OrderedCacheBreakpoints()
			if err != nil || !present || len(got) != 1 || got[0] != anchor {
				t.Fatalf("breakpoints=(%#v, %t, %v), want %#v", got, present, err, anchor)
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestOrderedCacheBreakpoints_RejectMalformedAndDuplicateCarriers(t *testing.T) {
	t.Parallel()
	anchor := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTL5m, "hello")
	valid, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		exts []aipapi.SemanticExtension
	}{
		{name: "duplicate", exts: []aipapi.SemanticExtension{valid, valid}},
		{name: "response direction", exts: []aipapi.SemanticExtension{{
			Namespace: valid.Namespace, Type: valid.Type, Implementor: valid.Implementor,
			Direction: aipapi.SemanticExtensionDirectionResponse, Presence: aipapi.SemanticExtensionValue, Data: valid.Data,
		}}},
		{name: "unknown version", exts: []aipapi.SemanticExtension{{
			Namespace: valid.Namespace, Type: valid.Type, Implementor: valid.Implementor,
			Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
			Data: json.RawMessage(`{"version":2,"anchors":[]}`),
		}}},
		{name: "unknown field", exts: []aipapi.SemanticExtension{{
			Namespace: valid.Namespace, Type: valid.Type, Implementor: valid.Implementor,
			Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
			Data: json.RawMessage(`{"version":1,"anchors":[],"extra":1}`),
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := orderedCall()
			call.SemanticExtensions = tc.exts
			if _, _, err := call.OrderedCacheBreakpoints(); err == nil {
				t.Fatal("accessor accepted a malformed carrier")
			}
			if err := call.Validate(); err == nil {
				t.Fatal("Validate accepted a malformed carrier")
			}
		})
	}
}

func TestOrderedCacheBreakpoints_DigestMismatchIsNotLayoutError(t *testing.T) {
	t.Parallel()
	anchor := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTLDefault, "different text")
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	call := orderedCall()
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	if err := call.Validate(); err != nil {
		t.Fatalf("digest mismatch must be an attempt-local mismatch, not a client layout error: %v", err)
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(call); err == nil {
		t.Fatal("resolver accepted an anchor bound to different content")
	}
}

func TestStripOrderedCacheBreakpoints_LeavesAutomaticCarrier(t *testing.T) {
	t.Parallel()
	ordered := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTL5m, "hello")
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{ordered})
	if err != nil {
		t.Fatal(err)
	}
	auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	call := orderedCall()
	call.SemanticExtensions = []aipapi.SemanticExtension{auto, ext}
	if !aipapi.StripOrderedCacheBreakpoints(&call) || len(call.SemanticExtensions) != 1 {
		t.Fatalf("extensions after strip = %#v", call.SemanticExtensions)
	}
	if _, present, err := call.AutomaticCacheControl(); err != nil || !present {
		t.Fatalf("automatic carrier lost: %t, %v", present, err)
	}
}

func TestWithoutOrderedCacheBreakpoints_WaivesOnlyOwnFrozenObligation(t *testing.T) {
	t.Parallel()
	other := aipapi.ExtensionRequirement{Namespace: "aip", Type: "prompt_cache_key", Implementor: "proxy"}
	req := aipapi.ProtocolRequirements{
		Capabilities:   []aipapi.Capability{aipapi.CapabilityOrderedCacheBreakpoints, aipapi.CapabilityAutomaticCacheControl},
		ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement(), aipapi.AutomaticCacheControlRequirement(), other},
	}
	out := aipapi.WithoutOrderedCacheBreakpoints(req)
	if len(out.Capabilities) != 1 || out.Capabilities[0] != aipapi.CapabilityAutomaticCacheControl {
		t.Fatalf("capabilities = %#v", out.Capabilities)
	}
	if len(out.ExtensionTypes) != 2 {
		t.Fatalf("extensions = %#v", out.ExtensionTypes)
	}
	if len(req.Capabilities) != 2 || len(req.ExtensionTypes) != 3 {
		t.Fatal("input requirement set was mutated")
	}
}

func TestSupportsOrderedCacheBreakpoints_RequiresBothFacts(t *testing.T) {
	t.Parallel()
	caps := aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement()}}
	if aipapi.SupportsOrderedCacheBreakpoints(caps, support) {
		t.Fatal("automatic-only capability claimed ordered support")
	}
	caps = aipapi.NewBackendCaps(aipapi.CapabilityOrderedCacheBreakpoints)
	wrongSupport := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}}
	if aipapi.SupportsOrderedCacheBreakpoints(caps, wrongSupport) {
		t.Fatal("capability without exact extension claimed support")
	}
	if !aipapi.SupportsOrderedCacheBreakpoints(caps, support) {
		t.Fatal("both exact facts were rejected")
	}
}

func TestValidateOrderedCacheBreakpoints_RefusesInvalidLayouts(t *testing.T) {
	t.Parallel()
	callWith := func(anchors ...aipapi.OrderedCacheAnchor) aipapi.Call {
		call := orderedCall()
		ext, err := aipapi.NewOrderedCacheBreakpoints(anchors)
		if err != nil {
			t.Fatal(err)
		}
		call.SemanticExtensions = []aipapi.SemanticExtension{ext}
		return call
	}
	msg := func(i int, ttl aipapi.AutomaticCacheTTL) aipapi.OrderedCacheAnchor {
		return mustOrderedAnchor(t, "message", i, 0, ttl, fmt.Sprintf("text-%d", i))
	}
	cases := []struct {
		name    string
		call    aipapi.Call
		invalid bool
	}{
		{name: "valid", call: callWith(msg(0, aipapi.AutomaticCacheTTL5m))},
		{
			name: "cap",
			call: func() aipapi.Call {
				c := orderedCall()
				c.Items = envelopeItems(t, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{
					aipapi.TextPart("text-0"), aipapi.TextPart("text-1"), aipapi.TextPart("text-2"), aipapi.TextPart("text-3"),
				}})
				ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{
					msg(0, aipapi.AutomaticCacheTTL5m), mustOrderedAnchor(t, "message", 0, 1, aipapi.AutomaticCacheTTL5m, "text-1"),
					mustOrderedAnchor(t, "message", 0, 2, aipapi.AutomaticCacheTTL5m, "text-2"), mustOrderedAnchor(t, "message", 0, 3, aipapi.AutomaticCacheTTL5m, "text-3"),
				})
				if err != nil {
					t.Fatal(err)
				}
				c.SemanticExtensions = []aipapi.SemanticExtension{ext}
				return c
			}(),
			invalid: false,
		},
		{
			name: "one hour after short",
			call: func() aipapi.Call {
				c := orderedCall()
				c.Items = envelopeItems(t, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("text-0"), aipapi.TextPart("text-1")}})
				ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{msg(0, aipapi.AutomaticCacheTTL5m), mustOrderedAnchor(t, "message", 0, 1, aipapi.AutomaticCacheTTL1h, "text-1")})
				if err != nil {
					t.Fatal(err)
				}
				c.SemanticExtensions = []aipapi.SemanticExtension{ext}
				return c
			}(),
			invalid: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := aipapi.ValidateOrderedCacheBreakpoints(tc.call)
			if tc.invalid && err == nil {
				t.Fatal("invalid layout accepted")
			}
			if !tc.invalid && err != nil {
				t.Fatalf("valid layout rejected: %v", err)
			}
		})
	}
}

func TestValidateOrderedCacheBreakpoints_AutomaticInteractions(t *testing.T) {
	t.Parallel()
	auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	call := orderedCall()
	anchor := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTL1h, "hello")
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{auto, ext}
	if err := aipapi.ValidateOrderedCacheBreakpoints(call); err != nil {
		t.Fatalf("same effective TTL on last block must be a no-op: %v", err)
	}
	conflict := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTL5m, "hello")
	conflictExt, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{conflict})
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{auto, conflictExt}
	if err := aipapi.ValidateOrderedCacheBreakpoints(call); err == nil {
		t.Fatal("conflicting final-block TTL accepted")
	}
}

func TestOrderedCacheBreakpointData_IsContentFree(t *testing.T) {
	t.Parallel()
	anchor := mustOrderedAnchor(t, "message", 0, 0, aipapi.AutomaticCacheTTLDefault, "secret prompt body")
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ext.Data), "secret prompt body") {
		t.Fatalf("carrier leaked content: %s", ext.Data)
	}
}
