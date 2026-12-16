package acp

import (
	"io"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type panickingStdoutReader struct {
	reads atomic.Int32
}

func (r *panickingStdoutReader) Read([]byte) (int, error) {
	r.reads.Add(1)
	panic("stdout reader boom")
}

func (r *panickingStdoutReader) Close() error { return nil }

type panickingStdoutProcess struct {
	*fakeProcess
	stdout io.ReadCloser
}

func (p *panickingStdoutProcess) Stdout() io.ReadCloser { return p.stdout }

func TestStdioTransport_ReadLoopPanicIsIsolatedAndUnblocksClose(t *testing.T) {
	base := newFakeProcess(t)
	reader := &panickingStdoutReader{}
	proc := &panickingStdoutProcess{fakeProcess: base, stdout: reader}
	tr := newStdioTransportWithOptions(proc, nil, TransportOptions{})

	deadline := time.Now().Add(2 * time.Second)
	for reader.reads.Load() == 0 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if reader.reads.Load() == 0 {
		t.Fatal("stdout reader was never invoked")
	}

	done := make(chan error, 1)
	go func() { done <- tr.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close after recovered reader panic: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung after recovered reader panic")
	}
}
