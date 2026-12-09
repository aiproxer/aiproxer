package openairesponses

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestResponseIDFromCancelPathUsesLastCancelSegment(t *testing.T) {
	t.Parallel()
	got := responseIDFromCancelPath("/v1/responses/fake-id/cancel/responses/real-id/cancel")
	if got != "real-id" {
		t.Fatalf("responseIDFromCancelPath returned %q, want real-id", got)
	}
}

type encodeTestExecutor struct{}

func (e *encodeTestExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}), nil
}

func (e *encodeTestExecutor) WallClock() func() time.Time { return nil }

func (e *encodeTestExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return nil
}

func testCallWithSession(aLegID, sessionID string) *aipapi.Call {
	return &aipapi.Call{Session: aipapi.SessionRef{ALegID: aLegID, AuthoritativeSessionID: sessionID}}
}
