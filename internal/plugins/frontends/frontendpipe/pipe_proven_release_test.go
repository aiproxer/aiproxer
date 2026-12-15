package frontendpipe_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

type discardRawCapture struct{}

func (discardRawCapture) WriteRaw(_ context.Context, _ traffic.Leg, _ traffic.CaptureMeta, _ []byte) error {
	return nil
}

type fixupExec struct{ calls atomic.Int32 }

func (e *fixupExec) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	e.calls.Add(1)
	return aipapi.NewFixedEventStream(nil), nil
}

func (*fixupExec) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (*fixupExec) WallClock() func() time.Time { return nil }

var _ aipsdk.ExecutorView = (*fixupExec)(nil)

func fixupDecoded() *frontendpipe.Decoded {
	return &frontendpipe.Decoded{
		Stream: true,
		Call: &aipapi.Call{Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "input"}},
		}}},
	}
}

// chanGate is a one-shot entered/release rendezvous for holding a request
// inside a chosen pipeline stage while the test observes a queued waiter.
type chanGate struct {
	entered chan struct{}
	release chan struct{}

	enterOnce sync.Once
	openOnce  sync.Once
}

func newChanGate() *chanGate {
	return &chanGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *chanGate) signalEntered() {
	g.enterOnce.Do(func() { close(g.entered) })
}

func (g *chanGate) waitReleased() { <-g.release }

func (g *chanGate) open() {
	g.openOnce.Do(func() { close(g.release) })
}

func waitGate(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitWaiters(t *testing.T, l *decodeqos.Limiter, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := l.Stats().Waiters; got == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("waiters = %d, want %d (stats=%+v)", l.Stats().Waiters, want, l.Stats())
}

func serveAsync(spec *frontendpipe.Spec[struct{}], body []byte, rec *httptest.ResponseRecorder) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/create", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		frontendpipe.ServeHTTP(spec, rec, req)
	}()
	return done
}

// blockingInvalidJSONWire holds the first invalid-JSON response write (the
// post-Guard decode-error exit) until released, keeping the holder's
// post-Guard window deterministically open.
type blockingInvalidJSONWire struct {
	frontendpipe.OpenAIWire
	gate *chanGate
}

func (w *blockingInvalidJSONWire) WriteInvalidJSON(rw http.ResponseWriter) error {
	w.gate.signalEntered()
	w.gate.waitReleased()
	return w.OpenAIWire.WriteInvalidJSON(rw)
}

// TestPipeProvenPath_WaiterRetainsBytesAfterHolderExit pins the proven-capture
// release order: retained bytes must be uncharged before (or with) the count
// token, so a waiter woken by the holder's decode exit can retain its body
// inside a byte budget the holder saturated alone. The holder is held in its
// post-Guard window (AfterDecode on success, the error-response write on
// decode error) so the assertion cannot pass by racing the deferred raw close.
func TestPipeProvenPath_WaiterRetainsBytesAfterHolderExit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		decodeErr  error
		wantHolder int
		wantExec   int32
	}{
		{name: "success", wantHolder: http.StatusOK, wantExec: 2},
		{name: "decode_error", decodeErr: errors.New("decode failed"), wantHolder: http.StatusBadRequest, wantExec: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := buildJSONPayload(1024)
			budget := int64(len(body))
			limiter := decodeqos.New(1, budget, decodeqos.WithQueue(10, 10*time.Second))
			exec := &fixupExec{}
			spec := retentionSpec(exec)
			spec.DecodeAdmission = limiter
			spec.TrafficPorts.Raw = httpcontract.CopyingRawCapture(discardRawCapture{})
			spec.MaxRequestBodyBytes = budget

			decodeGate := newChanGate()
			defer decodeGate.open()
			var decodeCalls atomic.Int32
			spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				if decodeCalls.Add(1) == 1 {
					decodeGate.signalEntered()
					decodeGate.waitReleased()
					if tc.decodeErr != nil {
						return nil, tc.decodeErr
					}
				}
				return fixupDecoded(), nil
			}

			holderGate := newChanGate()
			defer holderGate.open()
			if tc.decodeErr != nil {
				spec.Wire = &blockingInvalidJSONWire{gate: holderGate}
			} else {
				var afterCalls atomic.Int32
				spec.AfterDecode = func(context.Context, *frontendpipe.Decoded) error {
					if afterCalls.Add(1) == 1 {
						holderGate.signalEntered()
						holderGate.waitReleased()
					}
					return nil
				}
			}

			holderRec := httptest.NewRecorder()
			holderDone := serveAsync(&spec, body, holderRec)
			waitGate(t, decodeGate.entered, "holder decode entry")

			waiterRec := httptest.NewRecorder()
			waiterDone := serveAsync(&spec, body, waiterRec)
			waitWaiters(t, limiter, 1)

			decodeGate.open()
			waitGate(t, holderGate.entered, "holder post-Guard window")

			waitGate(t, waiterDone, "waiter completion while holder is held post-Guard")
			if waiterRec.Code != http.StatusOK {
				t.Fatalf("waiter status=%d Retry-After=%q body=%s, want 200 (bytes must free before the count token wakes the waiter)",
					waiterRec.Code, waiterRec.Header().Get("Retry-After"), waiterRec.Body.String())
			}
			if got := waiterRec.Header().Get("Retry-After"); got != "" {
				t.Fatalf("waiter Retry-After=%q, want absent on queued success", got)
			}

			holderGate.open()
			waitGate(t, holderDone, "holder completion")
			if holderRec.Code != tc.wantHolder {
				t.Fatalf("holder status=%d, want %d", holderRec.Code, tc.wantHolder)
			}
			if got := exec.calls.Load(); got != tc.wantExec {
				t.Fatalf("execute calls=%d, want %d", got, tc.wantExec)
			}
			stats := limiter.Stats()
			if stats.Inflight != 0 || stats.SaturatedRejects != 0 {
				t.Fatalf("stats=%+v, want drained limiter with no saturated rejects", stats)
			}
		})
	}
}

// TestPipeSaturatedRetain_IncrementsSaturatedRejects pins M2: byte-saturation
// rejects on the production retain paths (proven retained read and legacy
// post-read TryRetain) increment SaturatedRejects exactly once per request.
func TestPipeSaturatedRetain_IncrementsSaturatedRejects(t *testing.T) {
	t.Run("proven_retained_read", func(t *testing.T) {
		body := buildJSONPayload(8192)
		budget := int64(len(body))
		limiter := decodeqos.New(2, budget, decodeqos.WithQueue(4, 5*time.Second))
		hold, ok, err := limiter.TryRetain(context.Background(), 1)
		if err != nil || !ok {
			t.Fatalf("pre-hold retain: ok=%v err=%v", ok, err)
		}
		defer hold()

		exec := &fixupExec{}
		spec := retentionSpec(exec)
		spec.DecodeAdmission = limiter
		spec.TrafficPorts.Raw = httpcontract.CopyingRawCapture(discardRawCapture{})
		spec.MaxRequestBodyBytes = budget
		decoded := false
		spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			decoded = true
			return fixupDecoded(), nil
		}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/create", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		frontendpipe.ServeHTTP(&spec, rec, req)

		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
			t.Fatalf("status=%d Retry-After=%q, want 429+Retry-After on saturated retain", rec.Code, rec.Header().Get("Retry-After"))
		}
		if decoded || exec.calls.Load() != 0 {
			t.Fatalf("decode/exec ran on saturated retain: decoded=%t exec=%d", decoded, exec.calls.Load())
		}
		if got := limiter.Stats().SaturatedRejects; got != 1 {
			t.Fatalf("SaturatedRejects=%d, want 1 for the saturated retained read", got)
		}
	})

	t.Run("legacy_post_read_retain", func(t *testing.T) {
		body := buildJSONPayload(32)
		limiter := decodeqos.New(2, 100, decodeqos.WithQueue(4, 5*time.Second))
		hold, ok, err := limiter.TryRetain(context.Background(), 100)
		if err != nil || !ok {
			t.Fatalf("pre-hold retain: ok=%v err=%v", ok, err)
		}
		defer hold()

		exec := &fixupExec{}
		spec := retentionSpec(exec)
		spec.DecodeAdmission = limiter
		// No proven raw capture: the legacy leg charges bytes after the read.
		decoded := false
		spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			decoded = true
			return fixupDecoded(), nil
		}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/create", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		frontendpipe.ServeHTTP(&spec, rec, req)

		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
			t.Fatalf("status=%d Retry-After=%q, want 429+Retry-After on saturated legacy retain", rec.Code, rec.Header().Get("Retry-After"))
		}
		if decoded || exec.calls.Load() != 0 {
			t.Fatalf("decode/exec ran on saturated retain: decoded=%t exec=%d", decoded, exec.calls.Load())
		}
		if got := limiter.Stats().SaturatedRejects; got != 1 {
			t.Fatalf("SaturatedRejects=%d, want 1 for the saturated legacy retain", got)
		}
	})
}

// TestPipeQueueFull_RejectsBeforeExecutor pins handler-level queue-full
// rejection: with the active slot held and the single queue position claimed,
// the next arrival gets 429 + Retry-After before the executor.
func TestPipeQueueFull_RejectsBeforeExecutor(t *testing.T) {
	body := []byte(`{"model":"stub:body-model"}`)
	limiter := decodeqos.New(1, 1<<20, decodeqos.WithQueue(1, 10*time.Second))
	exec := &fixupExec{}
	spec := retentionSpec(exec)
	spec.DecodeAdmission = limiter

	decodeGate := newChanGate()
	defer decodeGate.open()
	var decodeCalls atomic.Int32
	spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		if decodeCalls.Add(1) == 1 {
			decodeGate.signalEntered()
			decodeGate.waitReleased()
		}
		return fixupDecoded(), nil
	}

	holderRec := httptest.NewRecorder()
	holderDone := serveAsync(&spec, body, holderRec)
	waitGate(t, decodeGate.entered, "holder decode entry")

	waiterRec := httptest.NewRecorder()
	waiterDone := serveAsync(&spec, body, waiterRec)
	waitWaiters(t, limiter, 1)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/create", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rejectedRec := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, rejectedRec, req)

	if rejectedRec.Code != http.StatusTooManyRequests || rejectedRec.Header().Get("Retry-After") != "1" {
		t.Fatalf("queue-full status=%d Retry-After=%q, want 429+Retry-After", rejectedRec.Code, rejectedRec.Header().Get("Retry-After"))
	}
	if got := exec.calls.Load(); got != 0 {
		t.Fatalf("execute calls=%d while slot held and queue full, want 0 (reject before executor)", got)
	}
	if got := limiter.Stats().QueueFullRejects; got != 1 {
		t.Fatalf("QueueFullRejects=%d, want 1", got)
	}

	decodeGate.open()
	waitGate(t, holderDone, "holder completion")
	waitGate(t, waiterDone, "waiter completion")
	if holderRec.Code != http.StatusOK || waiterRec.Code != http.StatusOK {
		t.Fatalf("holder=%d waiter=%d, want both 200 after release", holderRec.Code, waiterRec.Code)
	}
	if got := exec.calls.Load(); got != 2 {
		t.Fatalf("execute calls=%d, want 2", got)
	}
}
