package runtime_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/stretchr/testify/require"
)

// countingCompactionDetector counts every detector entry point the executor
// consults. It is the control for the nil-port case: it proves the request and
// release harness would reach the detector if a port were published.
type countingCompactionDetector struct {
	previewRequest  atomic.Int32
	requestOpened   atomic.Int32
	previewResponse atomic.Int32
	released        atomic.Int32
}

func (c *countingCompactionDetector) PreviewRequest(compaction.PreservationMeta, aipapi.Call) compaction.RequestPreview {
	c.previewRequest.Add(1)
	return compaction.RequestPreview{Kind: compaction.PreviewNone}
}

func (c *countingCompactionDetector) RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event {
	c.requestOpened.Add(1)
	return nil
}

func (c *countingCompactionDetector) PreviewResponse(compaction.PreservationMeta, aipapi.Event) compaction.ResponsePreview {
	c.previewResponse.Add(1)
	return compaction.ResponsePreview{Kind: compaction.PreviewNone}
}

func (c *countingCompactionDetector) ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event {
	c.released.Add(1)
	return nil
}

func zeroConsumerBackend() map[string]execbackend.Backend {
	return map[string]execbackend.Backend{
		"openai": openStubBackend(func() aipapi.ManagedEventStream {
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindCompaction, Status: aipapi.ItemStatusCompleted}},
				{Kind: aipapi.EventTextDelta, Delta: "compaction check"},
				{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
			})
		}),
	}
}

// TestCompaction_zeroConsumersNilPortNoDetectorWork proves the request path a
// generation without compaction consumers runs: with no published detector port
// and no bound consumer, a compaction-shaped request and its released compaction
// item stream unchanged and no detector work happens. The control run installs a
// counting detector on the same harness and shows the entry points it would
// otherwise reach.
func TestCompaction_zeroConsumersNilPortNoDetectorWork(t *testing.T) {
	t.Parallel()

	call := compactCall("ck-zero-consumers", bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now"))

	gated := compactionTestExecutor(t, nil, nil)
	gated.Backends = zeroConsumerBackend()
	gatedStream, err := gated.Execute(context.Background(), call)
	require.NoError(t, err)
	gatedEvents := drain(t, gatedStream)
	require.NotEmpty(t, gatedEvents)

	spy := &countingCompactionDetector{}
	control := compactionTestExecutor(t, spy, nil)
	control.Backends = zeroConsumerBackend()
	controlStream, err := control.Execute(context.Background(), compactCall("ck-zero-control", bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now")))
	require.NoError(t, err)
	controlEvents := drain(t, controlStream)

	// Zero consumer planes means no compaction preserver, so the pre-open
	// preview path stays closed even when a detector port is installed.
	require.Zero(t, spy.previewRequest.Load(), "no preserver may consult the request preview")
	require.NotZero(t, spy.requestOpened.Load(), "control must reach the request-opened observation")
	require.NotZero(t, spy.previewResponse.Load(), "control must reach the response preview")
	require.NotZero(t, spy.released.Load(), "control must reach the released-event observation")

	// Detection is observation-only: the released stream is identical with and
	// without a detector port.
	require.Equal(t, releaseShape(controlEvents), releaseShape(gatedEvents))
}

// releaseShape projects the client-visible shape of a released stream so two
// runs with distinct session identities stay comparable.
func releaseShape(events []aipapi.Event) []string {
	shape := make([]string, 0, len(events))
	for _, ev := range events {
		item := ""
		if ev.Item != nil {
			item = string(ev.Item.Kind) + "/" + string(ev.Item.Status)
		}
		shape = append(shape, string(ev.Kind)+"|"+ev.Delta+"|"+ev.FinishReason+"|"+item)
	}
	return shape
}

// TestCompaction_nilPortPreservesConsumerFreeRequest proves the nil detector port
// leaves a request that carries a compaction signature and a released compaction
// item exactly as the client and backend exchanged it.
func TestCompaction_nilPortPreservesConsumerFreeRequest(t *testing.T) {
	t.Parallel()

	ex := compactionTestExecutor(t, nil, nil)
	ex.Backends = zeroConsumerBackend()
	stream, err := ex.Execute(context.Background(), compactCall("ck-nil-port", bigItems("CONTEXT CHECKPOINT COMPACTION")))
	require.NoError(t, err)
	events := drain(t, stream)

	var compactionItems int
	var text []string
	for _, ev := range events {
		switch ev.Kind {
		case aipapi.EventItem:
			if ev.Item != nil && ev.Item.Kind == aipapi.ItemKindCompaction {
				compactionItems++
			}
		case aipapi.EventTextDelta:
			text = append(text, ev.Delta)
		}
	}
	require.Equal(t, 1, compactionItems, "released compaction item must pass through untouched")
	require.Contains(t, text, "compaction check")
}
