package frontendpipe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

type panicKeepaliveExecutor struct {
	retentionExecutor
	canonical func() (aipapi.EventStream, error)
}

func (e *panicKeepaliveExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return e.canonical()
}

type panicKeepaliveWriter struct {
	keepaliveStatusWriter
	on102 func()
}

func (w *panicKeepaliveWriter) WriteHeader(status int) {
	w.keepaliveStatusWriter.WriteHeader(status)
	if status == http.StatusProcessing && w.on102 != nil {
		w.on102()
		w.on102 = nil
	}
}

func TestHoldaliveProducerPanic(t *testing.T) {
	const child = "AIP_TEST_HOLDALIVE_PANIC"
	for _, after102 := range []bool{false, true} {
		name := fmt.Sprintf("after102=%t", after102)
		t.Run(name, func(t *testing.T) {
			if os.Getenv(child) == name {
				testHoldaliveProducerPanic(t, after102)
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHoldaliveProducerPanic$/^"+strings.ReplaceAll(name, "/", "$/^")+"$", "-test.count=1")
			cmd.Env = append(os.Environ(), child+"="+name)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("producer panic child failed: %v\n%s", err, out)
			} else if strings.Contains(string(out), "private-holdalive-panic-payload") {
				t.Fatalf("panic payload escaped into child diagnostics: %s", out)
			}
		})
	}
}

func testHoldaliveProducerPanic(t *testing.T, after102 bool) {
	const payload = "private-holdalive-panic-payload"
	gate := make(chan struct{})
	w := &panicKeepaliveWriter{}
	interval := time.Hour
	if after102 {
		interval = time.Millisecond
		w.on102 = func() { close(gate) }
	} else {
		close(gate)
	}
	canonicalCalls := 0
	run := func() (aipapi.EventStream, error) {
		<-gate
		panic(payload)
	}
	e := &panicKeepaliveExecutor{}
	e.canonical = func() (aipapi.EventStream, error) {
		canonicalCalls++
		return run()
	}
	spec := retentionSpec(e)
	spec.PreRequestKeepalive = aipsdk.FrontendKeepaliveConfig{Enabled: true, Interval: interval}
	var got execerr.Outcome
	spec.ClassifyExecute = func(err error) execerr.Outcome {
		got = execerr.ClassifyExecute(err)
		return got
	}
	request := func(w http.ResponseWriter) {
		r := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(buildJSONPayload(2048)))
		frontendpipe.ServeHTTP(&spec, w, r)
	}
	request(w)

	var panicErr *safety.PanicError
	if got.Kind != execerr.KindInternalError || !errors.As(got.Err, &panicErr) ||
		panicErr.Boundary() != safety.BoundaryWorker || panicErr.Operation() != "holdalive_producer" {
		t.Fatalf("unexpected classification: %+v", got)
	}
	statuses := w.Statuses()
	if len(statuses) == 0 || statuses[len(statuses)-1] != http.StatusInternalServerError {
		t.Fatalf("statuses = %v, want final 500", statuses)
	}
	wantInfo := statuses[:len(statuses)-1]
	if after102 != (len(wantInfo) > 0) || slices.ContainsFunc(wantInfo, func(s int) bool { return s != http.StatusProcessing }) ||
		w.FlushCount() != 0 || strings.Contains(w.BodyString(), payload) {
		t.Fatalf("invalid response: statuses=%v flushes=%d body=%q", statuses, w.FlushCount(), w.BodyString())
	}
	if canonicalCalls != 1 {
		t.Fatalf("execute calls = %d, want 1", canonicalCalls)
	}
	e.canonical = func() (aipapi.EventStream, error) { return aipapi.NewFixedEventStream(nil), nil }
	ok := httptest.NewRecorder()
	request(ok)
	if ok.Code != http.StatusOK || ok.Body.String() != "stream-canonical-ok" {
		t.Fatalf("unrelated request failed: %d %q", ok.Code, ok.Body.String())
	}
}

type keepaliveStatusWriter struct {
	mu       sync.Mutex
	header   http.Header
	statuses []int
	flushes  int
	body     bytes.Buffer
}

func (w *keepaliveStatusWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *keepaliveStatusWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *keepaliveStatusWriter) WriteHeader(s int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.statuses = append(w.statuses, s)
}

func (w *keepaliveStatusWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushes++
}

func (w *keepaliveStatusWriter) count(status int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, s := range w.statuses {
		if s == status {
			n++
		}
	}
	return n
}

func (w *keepaliveStatusWriter) Statuses() []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	cp := make([]int, len(w.statuses))
	copy(cp, w.statuses)
	return cp
}

func (w *keepaliveStatusWriter) FlushCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushes
}

func (w *keepaliveStatusWriter) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}
