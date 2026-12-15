package openaicompat

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
)

// OpenResponses hands delegated backends the openairesponses live stream,
// whose concrete type asserts leglifecycle.BLegAttempt in its own package.
// This pins the same contract through the OpenResponses constructor surface.
func TestOpenResponsesStreamSatisfiesBLegAttempt(t *testing.T) {
	t.Parallel()
	rec := newInvokeRecorder()
	srv := newInvokeServer(t, rec)
	cli := openaicred.NewClient(srv.URL, "sk-test", srv.Client(), new(int))

	es, err := OpenResponses(context.Background(), cli, InvokeRequest{
		ProviderID: "test",
		Call:       invokeTestCall(),
		Candidate:  invokeTestCandidate("gpt-test"),
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, ok := any(es).(leglifecycle.BLegAttempt)
	if !ok || attempt == nil {
		t.Fatal("OpenResponses stream does not satisfy leglifecycle.BLegAttempt")
	}
	res := attempt.Cancel(context.Background(), leglifecycle.CancelCause{})
	if res.Mode != leglifecycle.CancelModeTransport {
		t.Fatalf("cancel mode = %v, want transport", res.Mode)
	}
}
