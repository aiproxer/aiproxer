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
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

type panicKeepaliveExecutor struct {
	testAssessorExecutor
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
	for _, wire := range []bool{false, true} {
		for _, after102 := range []bool{false, true} {
			name := fmt.Sprintf("wire=%t/after102=%t", wire, after102)
			t.Run(name, func(t *testing.T) {
				if os.Getenv(child) == name {
					testHoldaliveProducerPanic(t, wire, after102)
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
}

func testHoldaliveProducerPanic(t *testing.T, wire, after102 bool) {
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
	canonicalCalls, wireCalls := 0, 0
	run := func() (aipapi.EventStream, error) {
		<-gate
		panic(payload)
	}
	e := &panicKeepaliveExecutor{}
	e.canonical = func() (aipapi.EventStream, error) {
		canonicalCalls++
		return run()
	}
	e.assessFunc = func(_ context.Context, proof largebody.Proof) (largebody.Assessment, error) {
		return makeAcceptedAssessment(proof)
	}
	var spilled bool
	e.executeLargeFunc = func(_ context.Context, _ largebody.Assessment, src largebody.Source) (largebody.ExecutionResult, error) {
		wireCalls++
		completed, _ := src.(*largebody.CompletedSource)
		spilled = completed != nil && completed.HasSpilled()
		stream, err := run()
		return largebody.ExecutionResult{Stream: stream}, err
	}
	spec := newKeepaliveTestSpec(keepaliveSpecOptions{
		streamMode:          true,
		preRequestKeepalive: aipsdk.FrontendKeepaliveConfig{Enabled: true, Interval: interval},
		exec:                e,
	})
	dir := t.TempDir()
	spec.LargePayload.SpoolDir = dir
	spec.LargePayload.MemorySpoolBytes = 256
	spec.LargePayload.Enabled = wire
	spec.LargePayload.ThresholdBytes = 1024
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
	if (wire && (wireCalls != 1 || canonicalCalls != 0)) || (!wire && (canonicalCalls != 1 || wireCalls != 0)) {
		t.Fatalf("unexpected execution count: canonical=%d wire=%d", canonicalCalls, wireCalls)
	}
	if wire && !spilled {
		t.Fatal("accepted wire request did not exercise disk spool ownership")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("spool not reclaimed: %v, %v", entries, err)
	}

	spec.LargePayload.Enabled = false
	e.canonical = func() (aipapi.EventStream, error) { return aipapi.NewFixedEventStream(nil), nil }
	ok := httptest.NewRecorder()
	request(ok)
	if ok.Code != http.StatusOK || ok.Body.String() != "stream-canonical-ok" {
		t.Fatalf("unrelated request failed: %d %q", ok.Code, ok.Body.String())
	}
}
