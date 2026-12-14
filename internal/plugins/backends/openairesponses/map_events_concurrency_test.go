package openairesponses

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingBody blocks in Read until Close releases it, mirroring a live
// upstream body with no frame in flight.
type blockingBody struct {
	entered   chan struct{}
	release   chan struct{}
	closeOnce sync.Once
}

func newBlockingBody() *blockingBody {
	return &blockingBody{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (b *blockingBody) Read([]byte) (int, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return 0, io.EOF
}

func (b *blockingBody) Close() error {
	b.closeOnce.Do(func() { close(b.release) })
	return nil
}

func TestResponsesStream_CloseConcurrentWhileRecvBlocked(t *testing.T) {
	t.Parallel()
	body := newBlockingBody()
	es := newResponsesStream(newLeanResponsesSSESource(body, nil), 0, false)
	s, ok := es.(*responsesStream)
	if !ok {
		t.Fatalf("newResponsesStream returned %T", es)
	}

	recvErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := s.Recv(context.Background())
		recvErr <- err
	})

	waitTimer := time.NewTimer(2 * time.Second)
	defer waitTimer.Stop()
	select {
	case <-body.entered:
	case <-waitTimer.C:
		t.Fatal("Recv did not reach body Read")
	}

	const n = 32
	var closes sync.WaitGroup
	for range n {
		closes.Go(func() {
			_ = s.Close()
		})
	}
	closes.Wait()
	wg.Wait()
	if err := <-recvErr; err != io.EOF {
		t.Fatalf("blocked Recv after Close = %v, want io.EOF", err)
	}
}

func TestResponsesStream_CloseConcurrentAfterEOF(t *testing.T) {
	t.Parallel()
	es := newResponsesStream(newLeanResponsesSSESource(io.NopCloser(strings.NewReader("")), nil), 0, false)
	s, ok := es.(*responsesStream)
	if !ok {
		t.Fatalf("newResponsesStream returned %T", es)
	}
	if _, err := s.Recv(context.Background()); err != io.EOF {
		t.Fatalf("recv: %v", err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = s.Close()
		})
	}
	wg.Wait()
}
