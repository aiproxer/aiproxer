package openailegacy

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// stallBody blocks Read until Close releases it, so concurrent-Close tests
// exercise leanSSESource itself rather than a chunk-source fake.
type stallBody struct {
	entered   chan struct{}
	release   chan struct{}
	closeOnce sync.Once
}

func (b *stallBody) Read([]byte) (int, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return 0, io.EOF
}

func (b *stallBody) Close() error {
	b.closeOnce.Do(func() { close(b.release) })
	return nil
}

func TestChatStream_CloseConcurrentWhileRecvBlocked(t *testing.T) {
	t.Parallel()
	body := &stallBody{entered: make(chan struct{}, 1), release: make(chan struct{})}
	es := newChatStream(newLeanSSESource(body, nil), 0, nil, false)
	s, ok := es.(*chatStream)
	if !ok {
		t.Fatalf("newChatStream returned %T", es)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = s.Recv(context.Background())
	})

	waitTimer := time.NewTimer(2 * time.Second)
	defer waitTimer.Stop()
	select {
	case <-body.entered:
	case <-waitTimer.C:
		t.Fatal("Recv did not reach source read")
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
}

func TestChatStream_CloseConcurrentAfterEOF(t *testing.T) {
	t.Parallel()
	es := newChatStream(newLeanSSESource(io.NopCloser(strings.NewReader("")), nil), 0, nil, false)
	s, ok := es.(*chatStream)
	if !ok {
		t.Fatalf("newChatStream returned %T", es)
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
