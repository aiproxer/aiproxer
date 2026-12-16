package app

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
)

type defaultRetryStore struct{}

func (defaultRetryStore) AppendIntentOutcome(context.Context, terminalwork.WorkRecord) (terminalwork.AppendIntentOutcome, error) {
	return terminalwork.AppendIntentOutcome{}, nil
}

func (defaultRetryStore) LookupIntent(context.Context, string) (terminalwork.WorkRecord, bool, error) {
	return terminalwork.WorkRecord{}, false, nil
}

func (defaultRetryStore) PromotePending(context.Context, terminalwork.PromotePendingCommand) error {
	return nil
}

func TestNewAmbiguousAppendReconciler_DefaultRetryMinDoesNotHotLoop(t *testing.T) {
	r, err := NewAmbiguousAppendReconciler(defaultRetryStore{}, AmbiguousAppendReconcilerConfig{
		Clock: func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
		Pins:  NewGenerationPinTracker(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.backoff(1); got <= 0 {
		t.Fatalf("first retry delay = %s, want a positive default minimum", got)
	}
}
