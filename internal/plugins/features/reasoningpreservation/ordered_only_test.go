package reasoningpreservation_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call, artifacts := missingRestoreFixture(t)
	legacy := aipapi.Call{Messages: []aipapi.Message{assistantMsg(aipapi.TextPart("visible answer"))}}
	in := reasoningpreservation.RestoreInput{Action: reasoningpreservation.ActionRestore, Call: &legacy, Artifacts: artifacts, Eligible: true, ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}}}
	got := restoreMissing(t, in)
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("legacy restoration remains active: %+v", got)
	}
	in.Call = &call
	got = restoreMissing(t, in)
	if !got.Mutated || got.RestoredCount != 1 || call.Messages != nil {
		t.Fatalf("ordered restoration missed: %+v", got)
	}
}
