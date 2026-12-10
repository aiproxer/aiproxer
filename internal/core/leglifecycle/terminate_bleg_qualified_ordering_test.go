package leglifecycle

import (
	"context"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type publicationWitnessAttempt struct{ CloseOnlyAttempt }

func (publicationWitnessAttempt) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, io.EOF
}

type publicationWitnessContext struct {
	context.Context
	observe func()
}

func (ctx publicationWitnessContext) Err() error {
	ctx.observe()
	return ctx.Context.Err()
}

func TestQualifiedBLeg_PublicationSharesAcceptanceCriticalSection(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	leg := c.StartObservedALeg("shared", true, LiveFacts{Principal: "alice"})
	defer leg.End()
	observed := false
	ctx := publicationWitnessContext{Context: t.Context(), observe: func() {
		observed = true
		// Cancellation is checked inside the publication critical section.
		// Qualified acceptance owns this same mutex while resolving ambiguity.
		if c.mu.TryLock() {
			c.mu.Unlock()
			t.Error("B-leg publication can interleave with qualified acceptance")
		}
	}}
	if err := leg.RegisterBLeg(ctx, BLegHandle{ID: "selected", Attempt: publicationWitnessAttempt{}}); err != nil {
		t.Fatal(err)
	}
	if !observed {
		t.Fatal("publication cancellation boundary was not observed")
	}
}
