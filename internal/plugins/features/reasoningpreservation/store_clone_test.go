package reasoningpreservation_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestMemoryTurnStore_RetainedReasoningDoesNotAliasCallerSlices(t *testing.T) {
	t.Parallel()
	now, _ := newTestClock(time.Unix(1_700_000_000, 0).UTC())
	st := newMemoryStore(t, defaultStoreOptions(now))
	partition := reasoningpreservation.NewSessionPartition("session-clone")
	ctx := context.Background()

	summary := json.RawMessage(`[{"type":"summary_text","text":"s"}]`)
	content := json.RawMessage(`[{"type":"reasoning_text","text":"c"}]`)
	encrypted := json.RawMessage(`"cipher"`)
	wantSummary := string(summary)
	wantContent := string(content)
	wantEncrypted := string(encrypted)

	part := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIChatTextV1,
			Summary:                 summary,
			SummaryPresent:          true,
			Content:                 content,
			ContentPresent:          true,
			EncryptedContent:        encrypted,
			EncryptedContentPresent: true,
		},
	}
	artifact := sampleArtifact("turn-clone", "", 64)
	artifact.Reasoning = []reasoningpreservation.PlacedReasoning{placedReasoning(0, part)}
	if _, err := st.Append(ctx, partition, artifact); err != nil {
		t.Fatalf("Append: %v", err)
	}

	summary[0] = 'X'
	content[0] = 'Y'
	encrypted[0] = 'Z'

	snap, err := st.Snapshot(ctx, partition)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap) != 1 || len(snap[0].Reasoning) != 1 {
		t.Fatalf("snapshot shape: %d artifacts", len(snap))
	}
	rp := snap[0].Reasoning[0].Part.Reasoning
	if rp == nil {
		t.Fatal("retained reasoning part is nil")
	}
	if string(rp.Summary) != wantSummary {
		t.Fatalf("Summary aliased caller slice: got %q want %q", rp.Summary, wantSummary)
	}
	if string(rp.Content) != wantContent {
		t.Fatalf("Content aliased caller slice: got %q want %q", rp.Content, wantContent)
	}
	if string(rp.EncryptedContent) != wantEncrypted {
		t.Fatalf("EncryptedContent aliased caller slice: got %q want %q", rp.EncryptedContent, wantEncrypted)
	}
}
