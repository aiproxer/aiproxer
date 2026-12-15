package holdalive_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/holdalive"
	"github.com/stretchr/testify/require"
)

// With a composition-owned wheel attached, Wait's 102 cadence comes from a
// wheel slot instead of a per-request timer; the wire-visible behavior
// (repeated 102 while fn is pending, result preserved) is unchanged.
func TestWaitWheel_emits102WhilePending(t *testing.T) {
	t.Parallel()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	defer func() { _ = wheel.Close() }()
	ctx := stream.ContextWithTimerWheel(context.Background(), wheel)

	w := newSignalingWriter()
	fn := func(ctx context.Context) (string, error) {
		if err := w.awaitKeepalive(); err != nil {
			return "", err
		}
		// Stay pending across several more wheel intervals. 300ms (not 90ms)
		// keeps >=3 emissions even when the 5ms wheel tick quantizes to
		// the ~15.6ms Windows timer tick (effective cadence ~45ms).
		<-time.After(300 * time.Millisecond)
		return "done", nil
	}
	got, err := holdalive.Wait(ctx, w, holdalive.Config{Enabled: true, Interval: 20 * time.Millisecond}, fn, nil)
	require.NoError(t, err)
	require.Equal(t, "done", got)
	n := 0
	for _, s := range w.statuses {
		if s == http.StatusProcessing {
			n++
		}
	}
	require.GreaterOrEqual(t, n, 3, "statuses=%v", w.statuses)
}

func TestWaitWheel_cancelStillDrains(t *testing.T) {
	t.Parallel()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond, Workers: 1})
	defer func() { _ = wheel.Close() }()
	ctx, cancel := context.WithCancel(stream.ContextWithTimerWheel(context.Background(), wheel))
	w := newSignalingWriter()
	fn := func(ctx context.Context) (string, error) {
		if err := w.awaitKeepalive(); err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := holdalive.Wait(ctx, w, holdalive.Config{Enabled: true, Interval: 15 * time.Millisecond}, fn, nil)
		errCh <- err
	}()
	require.NoError(t, w.awaitKeepalive())
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after cancel")
	}
}
