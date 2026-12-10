package runtime

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	coreterm "github.com/aiproxer/aiproxer/internal/core/terminal"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
)

func mustProjectTerminalDecisionEvidence(t *testing.T, request requestTerminalFacts, attempt *attemptSession, p *responsePipeline) terminaldecision.Evidence {
	t.Helper()
	got, err := projectTerminalDecisionEvidence(request, attempt, p)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func mustTerminalDecisionInput(t *testing.T, owner *turnTerminal, cmd sdkterminal.Command, request requestTerminalFacts, attempt *attemptSession, p *responsePipeline, snapshot coreterm.AccumulatorSnapshot) terminaldecision.Input {
	t.Helper()
	got, err := owner.terminalDecisionInput(cmd, request, attempt, p, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func mustTerminalDecisionEvalInput(t *testing.T, owner *turnTerminal, cmd sdkterminal.Command, request requestTerminalFacts, attempt *attemptSession, p *responsePipeline, snapshot coreterm.AccumulatorSnapshot) terminaldecision.Input {
	t.Helper()
	got, err := owner.terminalDecisionEvalInput(cmd, request, attempt, p, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestTerminalDecisionSpillEvidence(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(s string) *aipapi.ContentBlob {
		t.Helper()
		source, err := session.Store(strings.NewReader(s), int64(len(s)))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	// Cross a reader chunk inside a Unicode space, then cross the policy cap
	// inside a multibyte rune. The blank user turn must not replace the objective.
	lead := strings.Repeat(" ", (32<<10)-1) + strings.Repeat("\u2003", spill.Threshold)
	body := strings.Repeat("x", terminaldecision.MaxEvidenceTextBytes-1) + "€" + strings.Repeat("z", spill.Threshold)
	objective := store(lead + body)
	blank := store(lead)
	plain := store(strings.Repeat("r", spill.Threshold))
	raw := store(`"` + strings.Repeat("r", spill.Threshold) + `\n"`)
	base := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: objective}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blank}}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "completion", Name: "attempt_completion"}},
	}
	request := func(result *aipapi.ToolResultItem) requestTerminalFacts {
		return requestTerminalFacts{call: aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("  initial"), aipapi.TextPart("  instruction  ")}}},
			Items:        append(append([]aipapi.Item{}, base...), aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: result}),
		}}
	}
	result := &aipapi.ToolResultItem{CallID: "completion", OutputBlob: plain}
	for _, tc := range []struct {
		name string
		res  *aipapi.ToolResultItem
	}{
		{"ordinary", result},
		{"raw", &aipapi.ToolResultItem{CallID: "completion", RawOutput: true, OutputBlob: raw}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := request(tc.res)
			got := mustProjectTerminalDecisionEvidence(t, in, nil, nil)
			// Recent text's cap lands in the user part's leading whitespace.
			if !got.ExplicitCompletion || got.Objective != strings.Repeat("x", terminaldecision.MaxEvidenceTextBytes-1) || got.RecentText != "initial\n  instruction" {
				t.Fatalf("completion = %v; objective bytes = %d; recent text = %q", got.ExplicitCompletion, len(got.Objective), got.RecentText)
			}
			if in.call.Items[0].Content[0].TextBlob != objective {
				t.Fatal("evidence changed baseline storage")
			}
		})
	}
	session.Close()
	provider := terminalDecisionProviderFunc{id: "test-provider", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		t.Fatal("terminal provider called with unreadable objective")
		return terminaldecision.Decision{}, nil
	}}
	turn := &turnTerminal{terminalDecisionProvider: provider, terminalDecisionProviderID: provider.ID(), terminalDecisionProviderHasID: true}
	got := turn.evaluateTerminalCandidate(t.Context(), sdkterminal.CommandNormalFinish, request(result), nil, nil, coreterm.NewAccumulatorSnapshot(nil, false))
	if got.Decision.Kind != terminaldecision.DecisionAllowStop || got.Decision.ReasonCode != terminalDecisionReasonInvalidInput {
		t.Fatalf("read failure did not use invalid-evidence outcome: %+v", got)
	}
}

func TestTerminalDecisionLargeSpillEvidenceAllocations(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(text string) *aipapi.ContentBlob {
		t.Helper()
		src, err := session.Store(strings.NewReader(text), int64(len(text)))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := aipapi.NewContentBlob(src)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	const allocationBudget = 1 << 20
	t.Run("raw tool result", func(t *testing.T) {
		raw := store(`"` + strings.Repeat("r", aipapi.MaxPartJSONBytes-2) + `"`)
		req := requestTerminalFacts{call: aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "objective"}}},
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "completion", Name: "attempt_completion"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "completion", RawOutput: true, OutputBlob: raw}},
		}}}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := projectTerminalDecisionEvidence(req, nil, nil)
		runtime.ReadMemStats(&after)
		if err != nil || !got.ExplicitCompletion || got.Objective != "objective" {
			t.Fatalf("completion=%v objective=%q err=%v", got.ExplicitCompletion, got.Objective, err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocationBudget {
			t.Fatalf("terminal evidence allocated %d bytes for %d-byte raw tool result; want <= %d", allocated, raw.Len(), allocationBudget)
		}
	})
	t.Run("text suffix", func(t *testing.T) {
		text := store(strings.Repeat("x", aipapi.MaxPartTextBytes))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		prefix, nonBlank, err := terminalDecisionPartPrefix(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: text}, terminalDecisionTextPrefix, true)
		runtime.ReadMemStats(&after)
		if err != nil || !nonBlank || prefix != strings.Repeat("x", terminalDecisionTextPrefix) {
			t.Fatalf("prefix bytes=%d nonblank=%v err=%v", len(prefix), nonBlank, err)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > allocationBudget {
			t.Fatalf("terminal prefix allocated %d bytes for %d-byte text; want <= %d", allocated, text.Len(), allocationBudget)
		}
	})
}
