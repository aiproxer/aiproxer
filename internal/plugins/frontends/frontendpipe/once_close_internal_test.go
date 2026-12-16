package frontendpipe

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type panickingCloseStream struct {
	closes int
}

func (s *panickingCloseStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, nil
}

func (s *panickingCloseStream) Close() error {
	s.closes++
	panic("close boom")
}

func TestOnceCloseStream_PanickingCloseIsContainedAndCached(t *testing.T) {
	inner := &panickingCloseStream{}
	owned := &onceCloseStream{EventStream: inner}

	first := owned.Close()
	if first == nil {
		t.Fatal("panicking Close reported success")
	}
	second := owned.Close()
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("second Close = %v, want cached %v", second, first)
	}
	if inner.closes != 1 {
		t.Fatalf("underlying Close ran %d times, want 1", inner.closes)
	}
}
