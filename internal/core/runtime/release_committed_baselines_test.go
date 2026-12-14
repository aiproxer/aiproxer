package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestReleaseCommittedBaselines_DropsRequestHistoryAfterCommittedDelta pins
// the #3049 hold-footprint contract: once the recv loop has released a
// committed delta (executor_recv_loop calls releaseCommittedBaselines when
// err == nil && OutputCommitted(ev) && terminal.committed()), the request
// call and its history must no longer be reachable from the turn facts. This
// pins the disarmed case (no continuation, terminal-decision, or
// customer-ingress retention armed); the armed cases legitimately retain
// history. Only the compact tool-name indexes derived from the history
// survive.
func TestReleaseCommittedBaselines_DropsRequestHistoryAfterCommittedDelta(t *testing.T) {
	t.Parallel()

	const sentinel = "hold-sentinel-request-history-payload"
	history := []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call-hist", Name: "lookup", Arguments: sentinel}},
		{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{{Text: sentinel}}},
	}
	spillReleased := 0
	s := &retryRecvStream{
		terminal:         &turnTerminal{spillRelease: func() { spillReleased++ }},
		responsePipeline: &responsePipeline{},
	}
	s.facts.baseline = aipapi.Call{ID: "req-1", Items: history}
	s.facts.ingressCall = aipapi.Call{ID: "req-1", Items: history}
	s.facts.conversationFilteredBaseline = aipapi.Call{ID: "req-1", Items: history}

	// A nil attempt models the plain committed-stream case: no continuation
	// or terminal-decision capability is armed, so nothing may keep the
	// prepared payload or the ingress history alive.
	releaseCommittedBaselines(s, nil)

	f := receiveRequestFacts(s)
	if len(f.baseline.Items) != 0 || len(f.ingressCall.Items) != 0 || len(f.conversationFilteredBaseline.Items) != 0 {
		t.Fatalf("request history retained after committed release: baseline=%d ingress=%d filtered=%d items",
			len(f.baseline.Items), len(f.ingressCall.Items), len(f.conversationFilteredBaseline.Items))
	}
	if f.baseline.ID != "req-1" {
		t.Fatalf("baseline identity lost after release: %q", f.baseline.ID)
	}
	if got := f.baselineToolNames["call-hist"]; got != "lookup" {
		t.Fatalf("baseline tool names = %v, want call-hist -> lookup retained", f.baselineToolNames)
	}
	if _, ok := f.ingressToolNames["lookup"]; !ok || !f.ingressHistoryIndexed {
		t.Fatalf("ingress tool names/index = %v/%v, want lookup retained and indexed", f.ingressToolNames, f.ingressHistoryIndexed)
	}
	if spillReleased != 1 {
		t.Fatalf("spillRelease calls = %d, want 1", spillReleased)
	}

	// A second committed delta must be a no-op: the release is idempotent
	// and does not re-run the spill release.
	releaseCommittedBaselines(s, nil)
	if spillReleased != 1 {
		t.Fatalf("spillRelease calls after second release = %d, want 1", spillReleased)
	}
}
