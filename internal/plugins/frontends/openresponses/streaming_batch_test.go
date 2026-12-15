package openresponses_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// readyStreamingEventStream reports buffered readiness over the shared
// streaming fake: the next Recv returns an event without waiting.
type readyStreamingEventStream struct {
	*streamingEventStream
	ready bool
}

func (s *readyStreamingEventStream) EventReady(context.Context) bool {
	if !s.ready {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pos < len(s.events)
}

func runStreamingBurst(t *testing.T, ready bool) (string, int) {
	t.Helper()
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "a"},
		{Kind: aipapi.EventTextDelta, Delta: "b"},
		{Kind: aipapi.EventTextDelta, Delta: "c"},
		{Kind: aipapi.EventResponseFinished},
	}
	stream := &readyStreamingEventStream{
		streamingEventStream: &streamingEventStream{events: events},
		ready:                ready,
	}
	handler := newStreamingHandler(&streamingExecutor{stream: stream})
	w := newStreamingResponseWriter()
	handler.ServeHTTP(w, streamingRequest(context.Background()))
	body, status, _, flushes := w.snapshot()
	require.Equal(t, http.StatusOK, status)
	return body, flushes
}

// Claim: a buffered burst of Responses events reaches the client with the
// same bytes as per-event flushing, but the whole burst (terminal and DONE
// included) is flushed once instead of once per wire event.
// Mutant: batching reorders or drops wire events, or still flushes per
// event -> FAIL.
// cancelMidBatchStream cancels the handler context on the fourth Recv and
// returns the context error, simulating a client/server deadline landing
// in the middle of a coalesced batch.
type cancelMidBatchStream struct {
	events []aipapi.Event
	pos    int
	cancel context.CancelFunc
}

func (s *cancelMidBatchStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.pos == 3 {
		s.cancel()
		return aipapi.Event{}, ctx.Err()
	}
	if s.pos >= len(s.events) {
		return aipapi.Event{}, context.Canceled
	}
	ev := s.events[s.pos]
	s.pos++
	return ev, nil
}

func (s *cancelMidBatchStream) Close() error { return nil }

func (s *cancelMidBatchStream) EventReady(context.Context) bool {
	return s.pos < len(s.events)
}

// Claim: events already written in a held batch are flushed before the
// handler unwinds on mid-batch cancellation, instead of stranding behind
// the held seam while the post-drive paths return without flushing.
// Mutant: post-drive error handling skips the dirty-batch flush (flushes==0
// with committed bytes buffered) -> FAIL.
func TestStreamingSSE_midBatchCancelFlushesWrittenBatch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &cancelMidBatchStream{
		events: []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
		},
		cancel: cancel,
	}
	handler := newStreamingHandler(&streamingExecutor{stream: stream})
	w := newStreamingResponseWriter()
	handler.ServeHTTP(w, streamingRequest(ctx))
	body, _, _, flushes := w.snapshot()
	require.Contains(t, body, "response.output_text.delta", "pre-cancel batch events must be written")
	require.GreaterOrEqual(t, flushes, 1, "pre-cancel batch bytes must be flushed before the handler returns")
}

func TestStreamingSSE_readyBurstBatchesFlushByteIdentical(t *testing.T) {
	t.Parallel()
	readyBody, readyFlushes := runStreamingBurst(t, true)
	plainBody, plainFlushes := runStreamingBurst(t, false)
	require.Equal(t, plainBody, readyBody, "batched bytes must equal per-event bytes")
	require.Equal(t, 1, readyFlushes, "terminal batch + DONE must flush exactly once")
	require.Greater(t, plainFlushes, readyFlushes, "non-ready stream must keep per-event flushes")
}
