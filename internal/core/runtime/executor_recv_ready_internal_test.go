package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// readyFastRailStream is the characterization script stream plus the
// buffered-readiness peek the executor seam forwards.
type readyFastRailStream struct {
	fastRailScriptStream
	ready bool
}

func (s *readyFastRailStream) EventReady(context.Context) bool {
	return s.ready && s.next < len(s.events)
}

func recvUntilTextDelta(t *testing.T, s *retryRecvStream) {
	t.Helper()
	for range 8 {
		ev, err := s.Recv(context.Background())
		require.NoError(t, err)
		if ev.Kind == aipapi.EventTextDelta {
			return
		}
	}
	t.Fatal("no text delta delivered")
}

// Claim: the executor ready peek reports true only in the committed
// fast-rail domain with a buffered inner event, and false in every other
// state (pre-commit, inner not ready, terminal finished) so the pump's
// blocking Recv remains the sole dispatch path whenever doubt exists.
// Mutant: peek fires pre-commit (a following Recv could fail over or block
// on replacement) or after finish -> FAIL.
func TestRetryRecvStream_EventReadyCommittedDomainOnly(t *testing.T) {
	t.Parallel()
	s := newCharacterizationStream(t, &readyFastRailStream{
		fastRailScriptStream: fastRailScriptStream{events: fastRailTextEvents()},
		ready:                true,
	})
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	require.False(t, s.EventReady(ctx), "pre-commit peek must be false")

	recvUntilTextDelta(t, s)
	require.True(t, s.EventReady(ctx), "committed with buffered inner events must peek ready")

	for range 8 {
		ev, err := s.Recv(ctx)
		require.NoError(t, err)
		if ev.Kind == aipapi.EventResponseFinished {
			break
		}
	}
	require.False(t, s.EventReady(ctx), "finished turn must not peek ready")
}

// Claim: while a continuation lifecycle marker is pending, the peek
// reports false even with a buffered inner event: the following Recv
// would consume the buffered started event as the marker and loop back
// to a blocking inner read inside the same call.
// Mutant: EventReady ignores continuationLifecyclePending -> pump
// suppresses the batch flush, Recv eats the marker, then blocks -> FAIL.
func TestRetryRecvStream_EventReadyFalseWhileContinuationLifecyclePending(t *testing.T) {
	t.Parallel()
	s := newCharacterizationStream(t, &readyFastRailStream{
		fastRailScriptStream: fastRailScriptStream{events: fastRailTextEvents()},
		ready:                true,
	})
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	recvUntilTextDelta(t, s)
	require.True(t, s.EventReady(ctx), "committed with buffered inner events must peek ready")

	p := s.responsePipeline
	p.eventsMu.Lock()
	p.continuationLifecyclePending = true
	p.eventsMu.Unlock()
	require.False(t, s.EventReady(ctx), "pending continuation lifecycle marker must suppress the peek")

	p.eventsMu.Lock()
	p.continuationLifecyclePending = false
	p.eventsMu.Unlock()
	require.True(t, s.EventReady(ctx), "clearing the marker restores readiness")
}

func TestRetryRecvStream_EventReadyFalseWhenInnerNotReady(t *testing.T) {
	t.Parallel()
	s := newCharacterizationStream(t, &readyFastRailStream{
		fastRailScriptStream: fastRailScriptStream{events: fastRailTextEvents()},
		ready:                false,
	})
	defer func() { _ = s.Close() }()
	ctx := context.Background()

	recvUntilTextDelta(t, s)
	require.False(t, s.EventReady(ctx), "inner without buffered events must not peek ready")
}
