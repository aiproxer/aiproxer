package spill

import (
	"context"
	"testing"
)

func TestReleaseCallbackContextRoundTrip(t *testing.T) {
	if got := ReleaseCallback(context.Background()); got != nil {
		t.Fatal("absent release callback must read as nil")
	}
	released := false
	ctx := WithReleaseCallback(context.Background(), func() { released = true })
	got := ReleaseCallback(ctx)
	if got == nil {
		t.Fatal("registered release callback must round-trip through context")
	}
	got()
	if !released {
		t.Fatal("release callback did not run")
	}
}
