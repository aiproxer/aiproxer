package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestCallerGoneDrainCapturesUsage proves the caller-cancel path uses the same
// evidence-only capture as the close path: the canceled request context is not
// the read context, and the provider's usage is retained on the attempt.
func TestCallerGoneDrainCapturesUsage(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	attempt.storeInner(newCancelUsageStream(
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ok"},
		cancelProviderUsageEvent(),
	))

	attempt.drainCallerGoneInner(context.Background())

	evidence, conflicts := attempt.billingEvidenceDrain()
	if len(conflicts) != 0 {
		t.Fatalf("drain conflicts = %+v, want none", conflicts)
	}
	if len(evidence) != 1 {
		t.Fatalf("drain evidence = %d, want exactly one provider usage frame", len(evidence))
	}
	ev := evidence[0].event
	if !ev.UsagePresence.InputTokens || ev.InputTokens != 1_000_000 {
		t.Fatalf("drained input = %d/%t, want 1M provider tokens", ev.InputTokens, ev.UsagePresence.InputTokens)
	}
	if !ev.UsagePresence.OutputTokens || ev.OutputTokens != 1_000_000 {
		t.Fatalf("drained output = %d/%t, want 1M provider tokens", ev.OutputTokens, ev.UsagePresence.OutputTokens)
	}
	if !ev.CostPresent || ev.CostNanoUnits != 125 {
		t.Fatalf("drained cost = %d/%t, want 125 nano", ev.CostNanoUnits, ev.CostPresent)
	}
}

// TestCallerGoneDrainNoEvidenceIsBounded proves the caller-cancel read keeps
// the existing one-second cap and invents no evidence when the provider sends
// nothing.
func TestCallerGoneDrainNoEvidenceIsBounded(t *testing.T) {
	t.Parallel()
	attempt := newAttemptSession(attemptSessionInput{})
	attempt.storeInner(&blockingNoEvidenceStream{})

	started := time.Now()
	attempt.drainCallerGoneInner(context.Background())
	elapsed := time.Since(started)
	if elapsed > cancelProviderEvidenceBudget+time.Second {
		t.Fatalf("caller-cancel drain took %s, want the existing bounded window", elapsed)
	}
	evidence, conflicts := attempt.billingEvidenceDrain()
	if len(evidence) != 0 || len(conflicts) != 0 {
		t.Fatalf("no-evidence drain produced evidence=%d conflicts=%d, want none", len(evidence), len(conflicts))
	}
}

type blockingNoEvidenceStream struct{}

func (*blockingNoEvidenceStream) Recv(ctx context.Context) (aipapi.Event, error) {
	<-ctx.Done()
	return aipapi.Event{}, ctx.Err()
}

func (*blockingNoEvidenceStream) Close() error { return nil }

func (*blockingNoEvidenceStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

var _ aipapi.ManagedEventStream = (*blockingNoEvidenceStream)(nil)
