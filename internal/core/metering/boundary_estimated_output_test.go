package metering

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func boundaryEstimatedLegUsage(t *testing.T, events ...aipapi.Event) usageevidence.LegUsage {
	t.Helper()
	acc := NewBoundaryAccumulator(BoundaryConfig{MaxTextBytes: 64, MaxMediaEntries: 8})
	acc.PrepareCall(aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage,
		Role: aipapi.RoleUser,
		Content: []aipapi.ContentPart{{
			Kind: aipapi.ContentPartText,
			Text: "ping",
		}},
	}}})
	acc.MarkAttempted()
	acc.MarkAccepted(true)
	for _, ev := range events {
		acc.ObserveProviderEvent(ev)
	}
	lu := usageevidence.DeriveLegUsage(usageevidence.LegUsageInput{
		Observations: acc.Snapshot().Observations(testBoundaryIdentity()),
	})
	if lu.Source != usageevidence.LegUsageSourceEstimated {
		t.Fatalf("DeriveLegUsage source = %q, want estimated (%+v)", lu.Source, lu)
	}
	if !lu.InputUncached.Present || lu.InputUncached.Value == 0 {
		t.Fatalf("InputUncached = %+v, want present non-zero estimate", lu.InputUncached)
	}
	return lu
}

func TestBoundaryEstimatedOutput_NoOutputEventsKeepsPresentZero(t *testing.T) {
	t.Parallel()
	lu := boundaryEstimatedLegUsage(t)
	want := usageevidence.Quantity{Value: 0, Present: true}
	if lu.OutputVisible != want {
		t.Fatalf("OutputVisible = %+v, want %+v", lu.OutputVisible, want)
	}
}

func TestBoundaryEstimatedOutput_UnmeasuredOutputEventsKeepOutputUnavailable(t *testing.T) {
	t.Parallel()
	cases := map[string]aipapi.Event{
		"reasoning delta": {
			Kind: aipapi.EventReasoningDelta, Delta: "thinking",
		},
		"reasoning opaque delta": {
			Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"opaque":true}`),
		},
		"reasoning part": {
			Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{Text: "thinking"},
		},
		"reasoning item": {
			Kind: aipapi.EventItem,
			Item: &aipapi.Item{
				Kind: aipapi.ItemKindMessage,
				Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{
					Kind:      aipapi.ContentPartReasoning,
					Reasoning: &aipapi.ReasoningPart{Text: "thinking"},
				}},
			},
		},
		"tool call started": {
			Kind: aipapi.EventToolCallStarted, ToolCallID: "call_1", ToolName: "get_weather",
		},
		"tool call args delta": {
			Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_1", Delta: `{"city":"Paris"}`,
		},
		"tool call finished": {
			Kind: aipapi.EventToolCallFinished, ToolCallID: "call_1",
		},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lu := boundaryEstimatedLegUsage(t, ev)
			if lu.OutputVisible.Present {
				t.Fatalf("OutputVisible = %+v, want unavailable: %s was observed without a local output-token measure", lu.OutputVisible, name)
			}
		})
	}
}
