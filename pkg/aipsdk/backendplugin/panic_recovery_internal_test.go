package backendplugin

import (
	"context"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type panickingCloseManaged struct {
	closes int
}

func (m *panickingCloseManaged) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, nil
}

func (m *panickingCloseManaged) Close() error {
	m.closes++
	panic("managed close boom")
}

func (m *panickingCloseManaged) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport}
}

func TestCancellationLifecycle_PanickingWorkerPublishesContainedResult(t *testing.T) {
	lifecycle := newCancellationLifecycle()
	req := controlCancelReq{reason: CancelReasonClient, outcome: true}
	lifecycle.observe(req)
	if !lifecycle.start(func(controlCancelReq) cancelWorkerResult {
		panic("cancellation worker boom")
	}) {
		t.Fatal("cancellation lifecycle refused a valid request")
	}
	result := lifecycle.wait()
	if result.res.Err == nil {
		t.Fatal("panicking cancellation worker reported success")
	}
	if result.reason != req.reason {
		t.Fatalf("reason = %q, want %q", result.reason, req.reason)
	}
}

func TestCloseManagedStreamOnce_RecoversPanickingClose(t *testing.T) {
	var once sync.Once
	stream := &panickingCloseManaged{}
	closeManagedStreamOnce(&once, stream)
	closeManagedStreamOnce(&once, stream)
	if stream.closes != 1 {
		t.Fatalf("Close ran %d times, want 1", stream.closes)
	}
}
