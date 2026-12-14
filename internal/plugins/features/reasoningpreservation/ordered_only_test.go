package reasoningpreservation_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call, artifacts := missingRestoreFixture(t)
	in := reasoningpreservation.RestoreInput{Action: reasoningpreservation.ActionRestore, Call: &call, Artifacts: artifacts, Eligible: true, ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}}}
	got := restoreMissing(t, in)
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("ordered restoration missed: %+v", got)
	}
}
