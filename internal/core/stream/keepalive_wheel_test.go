package stream_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestKeepaliveWheel_emitsDuringIdle(t *testing.T) {
	t.Parallel()
	wheel := newTestWheel(t, 5*time.Millisecond)
	inner := &delayedStream{
		events: []aipapi.Event{{Kind: aipapi.EventResponseFinished}},
		delay:  10 * time.Second,
	}
	ka := mustNewKeepalive(t, inner, stream.KeepaliveConfig{Interval: 40 * time.Millisecond, Wheel: wheel})
	defer func() { _ = ka.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ev, err := ka.Recv(ctx)
	require.NoError(t, err)
	require.Equal(t, aipapi.EventWarning, ev.Kind)
	require.Equal(t, stream.KeepaliveEventCode, ev.WarningCode)
}

func TestKeepaliveWheel_noSpuriousKeepaliveWhenActive(t *testing.T) {
	t.Parallel()
	wheel := newTestWheel(t, 5*time.Millisecond)
	inner := &delayedStream{
		events: []aipapi.Event{
			{Kind: aipapi.EventTextDelta, Delta: "a"},
			{Kind: aipapi.EventTextDelta, Delta: "b"},
			{Kind: aipapi.EventResponseFinished},
		},
		delay: 5 * time.Millisecond,
	}
	ka := mustNewKeepalive(t, inner, stream.KeepaliveConfig{Interval: 30 * time.Second, Wheel: wheel})
	defer func() { _ = ka.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, want := range []string{"a", "b", ""} {
		ev, err := ka.Recv(ctx)
		require.NoError(t, err)
		require.Equal(t, want, ev.Delta, "kind=%v code=%q", ev.Kind, ev.WarningCode)
	}
}

func TestKeepaliveWheel_cancelReturnsCallerError(t *testing.T) {
	t.Parallel()
	wheel := newTestWheel(t, 5*time.Millisecond)
	ka := mustNewKeepalive(t, &blockingRecvStream{unblock: make(chan struct{})}, stream.KeepaliveConfig{
		Interval: time.Hour, Wheel: wheel,
	})
	defer func() { _ = ka.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := ka.Recv(ctx)
		errCh <- err
	}()
	<-time.After(30 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Recv did not return after cancel")
	}
}

func TestKeepaliveWheel_closeDuringBlockedRecv(t *testing.T) {
	t.Parallel()
	wheel := newTestWheel(t, 5*time.Millisecond)
	ka := mustNewKeepalive(t, &blockingRecvStream{unblock: make(chan struct{})}, stream.KeepaliveConfig{
		Interval: time.Hour, Wheel: wheel,
	})
	errCh := make(chan error, 1)
	go func() {
		_, err := ka.Recv(context.Background())
		errCh <- err
	}()
	<-time.After(30 * time.Millisecond)
	require.NoError(t, ka.Close())
	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Recv did not return after Close")
	}
	require.NoError(t, ka.Close()) // idempotent, slot already released
}
