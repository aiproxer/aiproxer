package backendplugin_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

// rawJSONRichInvocation exercises every RawJSON-carrying mapping in
// CallFromInvocation: semantic-extension data, reasoning item and reasoning
// content-part opaque/exact fields, annotation and extension part data, and
// compaction/extension item opaque payloads.
func rawJSONRichInvocation() backendplugin.Invocation {
	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	return backendplugin.Invocation{
		RequestID: "r", AttemptID: "a", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "m",
		SemanticExtensions: []backendplugin.SemanticExtension{{
			Namespace: "acme", Type: "cachehint", Implementor: "vendor", Direction: "request",
			Presence: backendplugin.SemanticExtensionValue,
			Data:     backendplugin.RawJSONFromBytes([]byte(`{"hint":1}`)),
		}},
		Items: []backendplugin.InvocationItem{
			{
				Kind: "message", ID: "m1", Status: "completed", Role: backendplugin.RoleAssistant,
				Content: []backendplugin.InvocationContentPart{{
					Kind: backendplugin.PartKindReasoning,
					Reasoning: &backendplugin.InvocationReasoningPart{
						Dialect:          &dialect,
						Text:             strPtr("thought"),
						Signature:        strPtr("sig-1"),
						Opaque:           backendplugin.RawJSONFromBytes([]byte(`{"k":1}`)),
						Summary:          backendplugin.RawJSONFromBytes([]byte(`["s"]`)),
						Content:          backendplugin.RawJSONFromBytes([]byte(`["c"]`)),
						EncryptedContent: backendplugin.RawJSONFromBytes([]byte(`"enc"`)),
					},
				}},
			},
			{
				Kind: "message", ID: "m2", Status: "completed", Role: backendplugin.RoleUser,
				Content: []backendplugin.InvocationContentPart{{
					Kind:           backendplugin.PartKindAnnotation,
					AnnotationType: strPtr("citation"),
					AnnotationData: backendplugin.RawJSONFromBytes([]byte(`{"a":1}`)),
				}},
			},
			{
				Kind: "message", ID: "m3", Status: "completed", Role: backendplugin.RoleUser,
				Content: []backendplugin.InvocationContentPart{{
					Kind:          backendplugin.PartKindExtension,
					ExtensionType: strPtr("acme:part"),
					ExtensionData: backendplugin.RawJSONFromBytes([]byte(`{"type":"acme:part","payload":true}`)),
				}},
			},
			{
				Kind: "reasoning", ID: "rs-1", Status: "completed",
				Reasoning: &backendplugin.InvocationReasoningItem{
					Dialect:          &dialect,
					Text:             strPtr("thought"),
					Signature:        strPtr("sig-1"),
					Opaque:           backendplugin.RawJSONFromBytes([]byte(`{"k":1}`)),
					Summary:          backendplugin.RawJSONFromBytes([]byte(`["s"]`)),
					Content:          backendplugin.RawJSONFromBytes([]byte(`["c"]`)),
					EncryptedContent: backendplugin.RawJSONFromBytes([]byte(`"enc"`)),
				},
			},
			{
				Kind: "compaction", ID: "cmp-1", Status: "completed",
				Compaction: &backendplugin.InvocationCompactionItem{
					EncapsulatedID:   "enc-1",
					Dialect:          "compact.v1",
					EncryptedContent: "gAAAAABpayload",
					Opaque:           backendplugin.RawJSONFromBytes([]byte(`{"ok":true}`)),
				},
			},
			{
				Kind: "extension", ID: "ext-1", Status: "completed",
				Extension: &backendplugin.InvocationExtensionItem{
					Namespace: "ns", Type: "beta", Implementor: "vendor", Direction: "input",
					Opaque: backendplugin.RawJSONFromBytes([]byte(`{"k":1}`)),
				},
			},
		},
	}
}

func TestCallFromInvocation_RawJSONRichInvocationAccepted(t *testing.T) {
	t.Parallel()
	if _, err := backendplugin.CallFromInvocation(rawJSONRichInvocation()); err != nil {
		t.Fatalf("rich RawJSON invocation rejected: %v", err)
	}
}

// Claim: a null exact-reasoning field is rejected through the lazy item path
// with the canonical field wording, for both reasoning items and reasoning
// content parts. Source: validateExactReasoningRawFields error format and
// the invocationItemPath shapes built in the validators. Mutant: reporting
// through the legacy "%s %s must not be null" wording (space, no "JSON
// array") or through a Content path for an item fails the substring checks.
func TestCallFromInvocation_ReasoningNullExactFieldReportsItemPath(t *testing.T) {
	t.Parallel()
	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)

	t.Run("reasoning item summary", func(t *testing.T) {
		t.Parallel()
		inv := rawJSONPlainInvocation()
		inv.Items[0] = backendplugin.InvocationItem{
			Kind: "reasoning", ID: "rs-1", Status: "completed",
			Reasoning: &backendplugin.InvocationReasoningItem{
				Dialect: &dialect, Summary: backendplugin.RawJSONNullValue(),
			},
		}
		_, err := backendplugin.CallFromInvocation(inv)
		if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
			t.Fatalf("err = %v, want ErrInvalidInvocation", err)
		}
		if want := "Items[0].Reasoning.summary must be a JSON array, not null"; !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want substring %q", err.Error(), want)
		}
	})

	t.Run("reasoning item encrypted invalid JSON", func(t *testing.T) {
		t.Parallel()
		inv := rawJSONPlainInvocation()
		inv.Items[0] = backendplugin.InvocationItem{
			Kind: "reasoning", ID: "rs-1", Status: "completed",
			Reasoning: &backendplugin.InvocationReasoningItem{
				Dialect:          &dialect,
				Summary:          backendplugin.RawJSONFromBytes([]byte(`[]`)),
				EncryptedContent: backendplugin.RawJSONFromBytes([]byte(`{invalid`)),
			},
		}
		_, err := backendplugin.CallFromInvocation(inv)
		if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
			t.Fatalf("err = %v, want ErrInvalidInvocation", err)
		}
	})

	t.Run("reasoning content part content", func(t *testing.T) {
		t.Parallel()
		inv := rawJSONPlainInvocation()
		inv.Items[0].Content[0] = backendplugin.InvocationContentPart{
			Kind: backendplugin.PartKindReasoning,
			Reasoning: &backendplugin.InvocationReasoningPart{
				Dialect: &dialect, Content: backendplugin.RawJSONNullValue(),
			},
		}
		_, err := backendplugin.CallFromInvocation(inv)
		if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
			t.Fatalf("err = %v, want ErrInvalidInvocation", err)
		}
		if want := "Items[0].Content[0].Reasoning.content must be a JSON array, not null"; !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want substring %q", err.Error(), want)
		}
	})
}

// Claim: the constant-field callers of exact-reasoning validation keep their
// bare field-name wording ("CanonicalEvent.summary ..."). Mutant: rendering
// the constant through an Items path (or vice versa) fails the check.
func TestCanonicalEventToProto_NullSummaryReportsFieldName(t *testing.T) {
	t.Parallel()
	_, err := backendplugin.CanonicalEventToProto(&backendplugin.CanonicalEvent{
		ReasoningSummary: backendplugin.RawJSONNullValue(),
	})
	if err == nil {
		t.Fatal("expected null summary rejection")
	}
	if want := "CanonicalEvent.summary must be a JSON array, not null"; !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want substring %q", err.Error(), want)
	}
}

// Claim: a failing tool-result structured part is reported under
// Items[i].ToolResult.StructuredParts[j], not under a Content path. Mutant:
// structuredPart rendering ".Content" (or dropping ".ToolResult") fails.
func TestCallFromInvocation_StructuredPartErrorReportsToolResultPath(t *testing.T) {
	t.Parallel()
	inv := rawJSONPlainInvocation()
	inv.Items[0] = backendplugin.InvocationItem{
		Kind: "tool_result", ID: "tr-1", Status: "completed",
		ToolResult: &backendplugin.InvocationToolResult{
			CallID: "c1",
			StructuredParts: []backendplugin.InvocationContentPart{
				{Kind: backendplugin.PartKindText, Text: strPtr("ok")},
				{Kind: backendplugin.PartKindText},
			},
		},
	}
	_, err := backendplugin.CallFromInvocation(inv)
	if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
		t.Fatalf("err = %v, want ErrInvalidInvocation", err)
	}
	if want := "Items[0].ToolResult.StructuredParts[1] requires text payload"; !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want substring %q", err.Error(), want)
	}
}

// Claim: slices returned in the canonical Call are owned copies — mutating
// them must not rewrite the Invocation's RawJSON payloads. Mutant: mapping a
// retained field from a read-only RawJSON view (aliasing r.data) makes the
// Bytes() assertions below observe the mutation.
func TestCallFromInvocation_ReturnedRawJSONCopiesAreIsolated(t *testing.T) {
	t.Parallel()
	inv := rawJSONRichInvocation()
	call, err := backendplugin.CallFromInvocation(inv)
	if err != nil {
		t.Fatalf("CallFromInvocation: %v", err)
	}

	call.SemanticExtensions[0].Data[0] = 'X'
	reasoningPart := call.Items[0].Content[0].Reasoning
	reasoningPart.Opaque[0] = 'X'
	reasoningPart.Summary[0] = 'X'
	reasoningPart.Content[0] = 'X'
	reasoningPart.EncryptedContent[0] = 'X'
	call.Items[1].Content[0].Annotation.Data[0] = 'X'
	call.Items[2].Content[0].Extension.Data[0] = 'X'
	reasoningItem := call.Items[3].Reasoning.Reasoning
	reasoningItem.Opaque[0] = 'X'
	reasoningItem.Summary[0] = 'X'
	reasoningItem.Content[0] = 'X'
	reasoningItem.EncryptedContent[0] = 'X'
	call.Items[4].Compaction.Opaque[0] = 'X'
	call.Items[5].Extension.Data[0] = 'X'

	checks := []struct {
		name string
		got  []byte
		want string
	}{
		{"semantic extension data", inv.SemanticExtensions[0].Data.Bytes(), `{"hint":1}`},
		{"reasoning part opaque", inv.Items[0].Content[0].Reasoning.Opaque.Bytes(), `{"k":1}`},
		{"reasoning part summary", inv.Items[0].Content[0].Reasoning.Summary.Bytes(), `["s"]`},
		{"reasoning part content", inv.Items[0].Content[0].Reasoning.Content.Bytes(), `["c"]`},
		{"reasoning part encrypted", inv.Items[0].Content[0].Reasoning.EncryptedContent.Bytes(), `"enc"`},
		{"annotation data", inv.Items[1].Content[0].AnnotationData.Bytes(), `{"a":1}`},
		{"extension part data", inv.Items[2].Content[0].ExtensionData.Bytes(), `{"type":"acme:part","payload":true}`},
		{"reasoning item opaque", inv.Items[3].Reasoning.Opaque.Bytes(), `{"k":1}`},
		{"reasoning item summary", inv.Items[3].Reasoning.Summary.Bytes(), `["s"]`},
		{"reasoning item content", inv.Items[3].Reasoning.Content.Bytes(), `["c"]`},
		{"reasoning item encrypted", inv.Items[3].Reasoning.EncryptedContent.Bytes(), `"enc"`},
		{"compaction opaque", inv.Items[4].Compaction.Opaque.Bytes(), `{"ok":true}`},
		{"extension item opaque", inv.Items[5].Extension.Opaque.Bytes(), `{"k":1}`},
	}
	for _, tc := range checks {
		if string(tc.got) != tc.want {
			t.Errorf("%s = %q after mutating the returned Call, want %q (RawJSON payload aliased)", tc.name, tc.got, tc.want)
		}
	}
}

// Regression gate for the RawJSON double-copy sites in the bridge: each
// present payload must be copied exactly once into the Call, and read-only
// validation must copy zero times. The budget was measured on the pre-fix
// tree (see failure output) and leaves slack for toolchain variation while
// still failing if the clone-of-clone pattern returns. Not parallel:
// AllocsPerRun reads process-wide counters.
func TestCallFromInvocation_RawJSONPayloadsAreCopiedOnce(t *testing.T) {
	testkit.SkipIfRace(t)
	inv := rawJSONRichInvocation()
	const maxAllocsPerCall = 82 // measured: 93 before the copy-once fix, 74 after it (go1.26)
	var callErr error
	allocs := testing.AllocsPerRun(50, func() {
		_, callErr = backendplugin.CallFromInvocation(inv)
	})
	if callErr != nil {
		t.Fatalf("CallFromInvocation: %v", callErr)
	}
	t.Logf("allocs per CallFromInvocation (rich RawJSON): %v", allocs)
	if allocs > maxAllocsPerCall {
		t.Fatalf("allocs per CallFromInvocation = %v, want <= %d (present RawJSON payloads must be copied once, validation must copy zero times)", allocs, maxAllocsPerCall)
	}
}

func rawJSONPlainInvocation() backendplugin.Invocation {
	return backendplugin.Invocation{
		RequestID: "r", AttemptID: "a", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "m",
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "m1", Status: "completed", Role: backendplugin.RoleAssistant,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: strPtr("hi")}},
		}},
	}
}
