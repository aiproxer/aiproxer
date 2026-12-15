package streampeek_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/streampeek"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestNewPrependFirst_recvOrder(t *testing.T) {
	t.Parallel()
	first := aipapi.Event{Kind: aipapi.EventMessageStarted}
	rest := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "x"},
		{Kind: aipapi.EventResponseFinished},
	})
	es := streampeek.NewPrependFirst(first, rest)
	ctx := context.Background()
	ev1, err := es.Recv(ctx)
	if err != nil || ev1.Kind != aipapi.EventMessageStarted {
		t.Fatalf("first: %+v err=%v", ev1, err)
	}
	ev2, err := es.Recv(ctx)
	if err != nil || ev2.Delta != "x" {
		t.Fatalf("second: %+v err=%v", ev2, err)
	}
	ev3, err := es.Recv(ctx)
	if err != nil || ev3.Kind != aipapi.EventResponseFinished {
		t.Fatalf("third: %+v err=%v", ev3, err)
	}
	if err := es.Close(); err != nil {
		t.Fatal(err)
	}
}

// readyScriptStream is a scripted stream with the buffered-readiness peek
// the executor forwards: ready only while an unconsumed event remains.
type readyScriptStream struct {
	evs   []aipapi.Event
	i     int
	ready bool
}

func (s *readyScriptStream) Recv(context.Context) (aipapi.Event, error) {
	if s.i >= len(s.evs) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}

func (s *readyScriptStream) Close() error { return nil }

func (s *readyScriptStream) EventReady(context.Context) bool {
	return s.ready && s.i < len(s.evs)
}

// readyManagedStream adds the managed lifecycle surface PeekFirst requires.
type readyManagedStream struct {
	readyScriptStream
}

func (s *readyManagedStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

// Claim: the prepended stream reports the buffered first event ready before
// any Recv, then delegates readiness to the rest stream, preserving order.
// Mutant: prependFirst hides the peek (executor never batches behind a
// PeekFirst backend) or consumes an event while peeking -> FAIL.
func TestPrependFirst_EventReadyReportsBufferedFirstThenRest(t *testing.T) {
	t.Parallel()
	rest := &readyScriptStream{evs: []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "x"},
		{Kind: aipapi.EventResponseFinished},
	}, ready: true}
	es := streampeek.NewPrependFirst(aipapi.Event{Kind: aipapi.EventMessageStarted}, rest)
	peeker, ok := es.(interface{ EventReady(context.Context) bool })
	if !ok {
		t.Fatal("prependFirst must implement the readiness peek")
	}
	ctx := context.Background()
	if !peeker.EventReady(ctx) {
		t.Fatal("buffered first event must report ready before any Recv")
	}
	ev, err := es.Recv(ctx)
	if err != nil || ev.Kind != aipapi.EventMessageStarted {
		t.Fatalf("first: %+v err=%v", ev, err)
	}
	if !peeker.EventReady(ctx) {
		t.Fatal("rest with buffered events must report ready")
	}
	rest.ready = false
	if peeker.EventReady(ctx) {
		t.Fatal("rest without buffered events must not report ready")
	}
	ev, err = es.Recv(ctx)
	if err != nil || ev.Delta != "x" {
		t.Fatalf("second: %+v err=%v", ev, err)
	}
}

// Claim: PeekFirst's managed wrapper exposes the same peek: the event
// PeekFirst already read is buffered, and later peeks delegate to the
// source stream the backend supplied.
// Mutant: managedPrependFirst hides EventReady -> the executor's committed
// peek always sees a non-peeking inner stream on PeekFirst backends -> FAIL.
func TestPeekFirst_EventReadyReportsBufferedRest(t *testing.T) {
	t.Parallel()
	src := &readyManagedStream{readyScriptStream: readyScriptStream{evs: []aipapi.Event{
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "x"},
		{Kind: aipapi.EventResponseFinished},
	}, ready: true}}
	ctx := context.Background()
	es, err := streampeek.PeekFirst(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	peeker, ok := es.(interface{ EventReady(context.Context) bool })
	if !ok {
		t.Fatal("managed prepend stream must implement the readiness peek")
	}
	if !peeker.EventReady(ctx) {
		t.Fatal("event already read by PeekFirst must report ready")
	}
	if _, err := es.Recv(ctx); err != nil {
		t.Fatal(err)
	}
	if !peeker.EventReady(ctx) {
		t.Fatal("source with buffered events must report ready after the peeked event")
	}
	src.ready = false
	if peeker.EventReady(ctx) {
		t.Fatal("source without buffered events must not report ready")
	}
}

func TestNewPrependFirst_nilRest_secondRecvEOF(t *testing.T) {
	t.Parallel()
	first := aipapi.Event{Kind: aipapi.EventMessageStarted}
	es := streampeek.NewPrependFirst(first, nil)
	ctx := context.Background()
	_, err := es.Recv(ctx)
	if err != nil {
		t.Fatalf("first recv: %v", err)
	}
	_, err = es.Recv(ctx)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("second recv: want io.EOF, got %v", err)
	}
}
