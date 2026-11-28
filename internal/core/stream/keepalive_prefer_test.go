package stream

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestPreferBufferedItemOrKeepalive_returnsBufferedItem(t *testing.T) {
	t.Parallel()
	ch := make(chan item, 1)
	want := aipapi.Event{Kind: aipapi.EventResponseStarted}
	ch <- item{ev: want, err: nil}

	got, err := preferBufferedItemOrKeepalive(ch, func() aipapi.Event {
		t.Fatal("keepalive must not be used when a buffered item exists")
		return aipapi.Event{}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != want.Kind {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestPreferBufferedItemOrKeepalive_closedChannel(t *testing.T) {
	t.Parallel()
	ch := make(chan item)
	close(ch)

	_, err := preferBufferedItemOrKeepalive(ch, func() aipapi.Event {
		t.Fatal("keepalive must not be used when channel is closed")
		return aipapi.Event{}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestPreferBufferedItemOrKeepalive_emptyUsesKeepalive(t *testing.T) {
	t.Parallel()
	ch := make(chan item, 1)
	var called bool
	got, err := preferBufferedItemOrKeepalive(ch, func() aipapi.Event {
		called = true
		return DefaultKeepaliveEvent()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("expected keepalive callback when channel empty")
	}
	if got.WarningCode != KeepaliveEventCode {
		t.Fatalf("got %#v", got)
	}
}

func TestKeepaliveDeliversReaderPanicAfterBufferedEvents(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ka, err := NewKeepalive(&bufferedPanicStream{}, KeepaliveConfig{Interval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ka.Close() }()
		ka.startReader()
		synctest.Wait()
		for _, code := range []string{"first", "second"} {
			event, err := ka.Recv(t.Context())
			if err != nil || event.WarningCode != code {
				t.Fatalf("buffered event %q: got %q, %v", code, event.WarningCode, err)
			}
		}
		_, err = ka.Recv(t.Context())
		if pe, ok := errors.AsType[*safety.PanicError](err); !ok || pe.Operation() != "stream_keepalive_reader" {
			t.Fatalf("expected classified reader panic, got %v", err)
		}
	})
}

type bufferedPanicStream struct{ reads int }

func (s *bufferedPanicStream) Recv(context.Context) (aipapi.Event, error) {
	s.reads++
	switch s.reads {
	case 1:
		return aipapi.Event{Kind: aipapi.EventWarning, WarningCode: "first"}, nil
	case 2:
		return aipapi.Event{Kind: aipapi.EventWarning, WarningCode: "second"}, nil
	default:
		panic("reader fault")
	}
}

func (*bufferedPanicStream) Close() error { return nil }
