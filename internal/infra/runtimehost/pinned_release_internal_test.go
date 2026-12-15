package runtimehost

import (
	"context"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Claim: releasing a pinned event stream detaches the pin so a retained
// completed stream cannot keep its generation reachable.
// Mutant: release only calls Pin.Release and leaves the pointer set -> FAIL.
func TestPinnedEventStream_releaseDetachesPin(t *testing.T) {
	t.Parallel()
	g := newGeneration("g-detach", GenActive, nil)
	pin := &Pin{gen: g, kind: PinProvider}
	s := &pinnedEventStream{inner: aipapi.NewFixedEventStream(nil)}
	s.pin.Store(pin)

	_, err := s.Recv(context.Background())
	require.ErrorIs(t, err, io.EOF)
	require.True(t, pin.released.Load())
	require.Nil(t, s.pin.Load(), "completed pinned stream must detach its pin")

	// Double release stays safe and idempotent.
	s.release()
	s.release()
	require.Nil(t, s.pin.Load())
}
