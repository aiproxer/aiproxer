package prefixreuse

import (
	"context"
	"testing"
	"time"
)

func TestStore_RetirementFencesInFlightConfirmation(t *testing.T) {
	for _, kind := range []string{"aleg", "generation"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t, nil, 1<<20, 8, time.Minute)
			f.start(t)
			f.seed(t, 1, "accepted")
			c := f.stage(t, 2, "in-flight")
			entered, proceed := make(chan struct{}), make(chan struct{})
			f.confirm = func(ctx context.Context, b CandidateBinding) (TurnReceipt, bool) {
				close(entered)
				<-proceed
				return TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, true
			}
			done := make(chan bool, 1)
			go func() { done <- f.s.Publish(t.Context(), c) }()
			<-entered
			if kind == "aleg" {
				f.s.RetireALeg("leg")
			} else {
				f.s.Retire()
			}
			close(proceed)
			if <-done {
				t.Fatal("retirement lost to an in-flight successful receipt")
			}
			if got := f.s.Stats().Entries; got != 0 {
				t.Fatalf("retired confirmation retained entries: %d", got)
			}
		})
	}
}
