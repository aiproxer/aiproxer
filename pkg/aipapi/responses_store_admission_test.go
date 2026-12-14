package aipapi_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAdmitCandidate_ResponsesStorageOptOutRequiresExactSupport(t *testing.T) {
	t.Parallel()

	store := aipapi.ExtensionRequirement{Namespace: "call", Type: "openairesponses.store"}
	unrelated := aipapi.ExtensionRequirement{Namespace: "call", Type: "vendor.unrelated"}
	for _, tc := range []struct {
		name          string
		value         string
		operation     aipapi.Operation
		supportStore  bool
		supportOpaque bool
		addUnrelated  bool
		want          aipapi.NegotiationKind
		missingOpaque bool
		missingExact  []aipapi.ExtensionRequirement
	}{
		{
			name: "exact opt-out without opaque support", value: "false",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, want: aipapi.NegotiationLossless,
		},
		{
			name: "JSON whitespace around false", value: " \t\r\nfalse \t\r\n",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, want: aipapi.NegotiationLossless,
		},
		{
			name: "missing opt-out is named", value: "false",
			operation: aipapi.OperationOpenAIResponses, want: aipapi.NegotiationReject,
			missingExact: []aipapi.ExtensionRequirement{store},
		},
		{
			name: "store true keeps opaque requirement", value: "true",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, want: aipapi.NegotiationReject,
			missingOpaque: true,
		},
		{
			name: "quoted false keeps opaque requirement", value: `"false"`,
			operation: aipapi.OperationOpenAIResponses, supportStore: true, want: aipapi.NegotiationReject,
			missingOpaque: true,
		},
		{
			name: "invalid JSON whitespace keeps opaque requirement", value: "\u00a0false",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, want: aipapi.NegotiationReject,
			missingOpaque: true,
		},
		{
			name: "false from another operation keeps opaque requirement", value: "false",
			operation: aipapi.OperationOpenAIChatCompletions, supportStore: true, want: aipapi.NegotiationReject,
			missingOpaque: true,
		},
		{
			name: "unrelated key still needs opaque support", value: "false",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, addUnrelated: true,
			want: aipapi.NegotiationReject, missingOpaque: true,
		},
		{
			name: "opaque support still requires the unrelated exact key", value: "false",
			operation: aipapi.OperationOpenAIResponses, supportStore: true, supportOpaque: true, addUnrelated: true,
			want: aipapi.NegotiationReject, missingExact: []aipapi.ExtensionRequirement{unrelated},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			extensions := map[string]json.RawMessage{store.Type: json.RawMessage(tc.value)}
			if tc.addUnrelated {
				extensions[unrelated.Type] = json.RawMessage(`{"enabled":true}`)
			}
			call := aipapi.Call{
				Invocation: aipapi.Invocation{Operation: tc.operation},
				Items: []aipapi.Item{
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
				},
				Extensions: extensions,
			}
			caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems)
			if tc.supportOpaque {
				caps[aipapi.CapabilityOpaqueExtensions] = struct{}{}
			}
			var support aipapi.DialectSupport
			if tc.supportStore {
				support.ExtensionTypes = []aipapi.ExtensionRequirement{store}
			}
			got := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{Call: call, BackendCaps: caps, DialectSupport: support})
			if got.Kind != tc.want || slices.Contains(got.Capability.Missing, aipapi.CapabilityOpaqueExtensions) != tc.missingOpaque ||
				!slices.Equal(got.Requirements.MissingExtensions, tc.missingExact) {
				t.Fatalf("admission = %+v, want %s with missing opaque %v and missing extensions %v", got, tc.want, tc.missingOpaque, tc.missingExact)
			}
		})
	}
}
