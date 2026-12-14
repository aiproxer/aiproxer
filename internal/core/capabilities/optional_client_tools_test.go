package capabilities

import (
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOptionalClientTools_CandidateAdmission(t *testing.T) {
	base := aipapi.Call{Tools: []aipapi.ToolDef{{Name: "edit"}}, ToolChoice: aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}}
	for _, tt := range []struct {
		name          string
		enable        bool
		mutate        func(*aipapi.Call)
		changeAttempt func(*aipapi.Call)
		want          aipapi.NegotiationKind
	}{
		{name: "disabled", want: aipapi.NegotiationReject},
		{name: "auto", enable: true, want: aipapi.NegotiationDowngrade},
		{name: "implicit auto", enable: true, mutate: func(c *aipapi.Call) { c.ToolChoice.Mode = "" }, want: aipapi.NegotiationDowngrade},
		{name: "required", enable: true, mutate: func(c *aipapi.Call) { c.ToolChoice.Mode = aipapi.ToolChoiceAny }, want: aipapi.NegotiationReject},
		{name: "named", enable: true, mutate: func(c *aipapi.Call) { c.ToolChoice = aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: "edit"} }, want: aipapi.NegotiationReject},
		{name: "none", enable: true, mutate: func(c *aipapi.Call) { c.ToolChoice.Mode = aipapi.ToolChoiceNone }, want: aipapi.NegotiationReject},
		{name: "allowed subset", enable: true, mutate: func(c *aipapi.Call) { c.ToolChoice.AllowedTools = []string{"edit"} }, want: aipapi.NegotiationReject},
		{name: "tool-call history", enable: true, mutate: func(c *aipapi.Call) {
			c.Items = []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "tool-1", Name: "edit"}}}
		}, changeAttempt: func(c *aipapi.Call) { c.Items = nil }, want: aipapi.NegotiationReject},
		{name: "ordered history", enable: true, mutate: func(c *aipapi.Call) {
			c.Items = []aipapi.Item{{Kind: aipapi.ItemKindToolResult}}
		}, want: aipapi.NegotiationReject},
		{name: "unsupported image remains hard", enable: true, mutate: func(c *aipapi.Call) {
			c.Items = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}}}}
		}, want: aipapi.NegotiationReject},
	} {
		t.Run(tt.name, func(t *testing.T) {
			call := aipapi.CloneCall(base)
			if tt.mutate != nil {
				tt.mutate(&call)
			}
			frozen := NewFailoverRequirementSet(call)
			attempt := aipapi.CloneCall(call)
			if tt.changeAttempt != nil {
				tt.changeAttempt(&attempt)
			}
			facts := CandidateFacts{FrozenRequirements: &frozen.Required, IgnoreOptionalClientTools: tt.enable, BaselineOptionalClientTools: frozen.OptionalClientTools}
			got := AdmitCandidate(t.Context(), attempt, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
			if got.Kind != tt.want {
				t.Fatalf("admission = %+v; want %s", got, tt.want)
			}
			if !slices.Contains(frozen.Required.Capabilities, aipapi.CapabilityTools) || len(call.Tools) != 1 {
				t.Fatal("candidate preparation changed baseline")
			}
			if got.Kind == aipapi.NegotiationDowngrade {
				if !slices.Contains(got.Capability.Downgraded, aipapi.CapabilityTools) || !StripOptionalClientTools(&attempt, got.Capability) || len(attempt.Tools) != 0 || attempt.ToolChoice.Mode != "" {
					t.Fatalf("negotiated downgrade did not project the attempt: %+v, %+v", got, attempt)
				}
				if second := AdmitCandidate(t.Context(), attempt, aipapi.Invocation{}, routing.AttemptCandidate{}, facts); second.Kind != aipapi.NegotiationLossless {
					t.Fatalf("recheck after stripping = %+v", second)
				}
			}
		})
	}
}
