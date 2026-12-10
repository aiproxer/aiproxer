package runtimebundle_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

type prefixCancelledStream struct {
	aipapi.ManagedEventStream
	paused   chan struct{}
	closedCh chan struct{}
	closeOne sync.Once
	recvs    int
}

func (s *prefixCancelledStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.recvs == 3 {
		close(s.paused)
		<-ctx.Done()
		return aipapi.Event{}, ctx.Err()
	}
	s.recvs++
	return s.ManagedEventStream.Recv(ctx)
}

func (s *prefixCancelledStream) Close() error {
	s.closeOne.Do(func() { close(s.closedCh) })
	return s.ManagedEventStream.Close()
}

// prefixPartialWriter signals when the consumed partial chunk has actually
// been written to the client. The stream barrier only proves the backend
// handed the chunk to the executor; under load the frontend may not have
// flushed it yet, and a cancellation landing first legitimately discards
// the buffered chunk at the keepalive select.
type prefixPartialWriter struct {
	*httptest.ResponseRecorder
	written chan struct{}
	once    sync.Once
}

func (w *prefixPartialWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if bytes.Contains(p, []byte("partial")) {
		w.once.Do(func() { close(w.written) })
	}
	return n, err
}

func TestPrefixReuseHTTP_CancelledOverlapKeepsNewerAcceptedHistory(t *testing.T) {
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
		f.cfg.Observability.Metrics.Enabled = true
		f.cfg.Observability.Metrics.Path = "/metrics"
	})
	one := f.post(t, prefixHTTPSeed, nil)
	if one.Code != 200 {
		t.Fatalf("seed: %d", one.Code)
	}
	s := &prefixCancelledStream{ManagedEventStream: aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "partial"}}), paused: make(chan struct{}), closedCh: make(chan struct{})}
	f.open = func(_ context.Context, call aipapi.Call) (aipapi.ManagedEventStream, error) {
		if call.Messages[len(call.Messages)-1].Parts[0].Text == "older" {
			return s, nil
		}
		return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Replace(prefixHTTPResume, "next", "older", 1)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(aipsdk.HeaderSessionID, one.Header().Get(aipsdk.HeaderSessionID))
	req.Header.Set(aipsdk.HeaderResumeToken, one.Header().Get(aipsdk.HeaderResumeToken))
	older := &prefixPartialWriter{ResponseRecorder: httptest.NewRecorder(), written: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handler.ServeHTTP(older, req)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-s.paused:
	case <-ctx.Done():
		t.Fatal("older turn never reached the mid-stream barrier")
	}
	select {
	case <-older.written:
	case <-ctx.Done():
		t.Fatal("older turn never wrote its consumed partial chunk")
	}
	newerBody := strings.Replace(prefixHTTPResume, "next", "newer", 1)
	newer := f.post(t, newerBody, one.Header())
	if newer.Code != 200 {
		t.Fatalf("overlapping ordinary turn: %d %s", newer.Code, newer.Body.String())
	}
	cancel()
	<-done
	// Handler completion does not by itself prove the bounded async cleanup
	// has run the stream Close yet; synchronize to the actual close.
	select {
	case <-s.closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not close a consumed partial stream")
	}
	if !strings.Contains(older.Body.String(), "partial") {
		t.Fatal("cancellation did not exercise and close a consumed partial stream")
	}
	if got := prefixHTTPStats(t, f.gen); got.Entries != 1 {
		t.Fatalf("cancelled stage corrupted accepted entry: %+v", got)
	}
	before := prefixHTTPStats(t, f.gen)
	if rec := f.post(t, newerBody, one.Header()); rec.Code != 200 {
		t.Fatalf("newer history lost after cancellation: %d", rec.Code)
	}
	after := prefixHTTPStats(t, f.gen)
	if after.VerifiedItems-before.VerifiedItems != 3 || after.Bytes != before.Bytes || after.Entries != 1 || len(f.calls) != 4 {
		t.Fatalf("cancelled candidate replaced/leaked newer history: before=%+v after=%+v calls=%d", before, after, len(f.calls))
	}
	if got := prefixDecisions(t, f.ps.Metrics.Registry); got["candidate_discarded"] != 1 || got["published"] != 3 {
		t.Fatalf("overlap decisions lost: %v", got)
	}
}

func TestPrefixReuseHTTP_SpilledHistoryResumesFromIndependentHeap(t *testing.T) {
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
	text := strings.Repeat("x", 106450)
	history := []string{fmt.Sprintf(`{"role":"user","content":%q}`, text)}
	want := []string{text, "answer", "next", "answer", "last"}
	var parent http.Header
	for turn, next := range []string{"", "next", "last"} {
		if turn > 0 {
			history = append(history, `{"role":"assistant","content":"answer"}`, fmt.Sprintf(`{"role":"user","content":%q}`, next))
		}
		temperature := 0.25 * float64(turn+1)
		tool := fmt.Sprintf("tool%d", turn)
		observed := false
		f.open = func(_ context.Context, call aipapi.Call) (aipapi.ManagedEventStream, error) {
			if len(call.Messages) != 2*turn+1 || call.Options.Temperature == nil || *call.Options.Temperature != temperature || len(call.Tools) != 1 || call.Tools[0].Name != tool {
				return nil, fmt.Errorf("turn %d lost current history/options/tools", turn)
			}
			if turn == 2 {
				f.prefix.Store.Close()
			}
			for i, message := range call.Messages {
				role := aipapi.RoleUser
				if i%2 == 1 {
					role = aipapi.RoleAssistant
				}
				if message.Role != role || len(message.Parts) != 1 {
					return nil, fmt.Errorf("turn %d message %d changed role/parts", turn, i)
				}
				part := message.Parts[0]
				content := part.Text
				if i == 0 {
					if part.TextBlob == nil || part.Text != "" {
						return nil, fmt.Errorf("turn %d request spill missing: blob=%t", turn, part.TextBlob != nil)
					}
					r, err := part.TextBlob.Open()
					if err != nil {
						return nil, err
					}
					payload, err := io.ReadAll(r)
					closeErr := r.Close()
					if err != nil || closeErr != nil {
						return nil, fmt.Errorf("request spill read/close: read=%v close=%v", err, closeErr)
					}
					content = string(payload)
				}
				if content != want[i] {
					return nil, fmt.Errorf("turn %d message %d content changed", turn, i)
				}
			}
			if turn == 1 {
				call.Messages[0].Parts[0] = aipapi.TextPart("caller mutation")
				call.Messages[2].Parts[0].Text = "caller mutation"
			}
			observed = true
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
		}
		body := fmt.Sprintf(`{"messages":[%s],"model":"prefix-fixture:fixture-model","tools":[{"type":"function","function":{"name":%q,"parameters":{"type":"object"}}}],"temperature":%g,"stream":%t}`, strings.Join(history, ","), tool, temperature, turn != 1)
		rec := f.post(t, body, parent)
		if rec.Code != 200 || !observed || !strings.Contains(rec.Body.String(), "answer") {
			t.Fatalf("turn %d: HTTP=%d observed=%t body=%s", turn, rec.Code, observed, rec.Body.String())
		}
		if turn == 0 {
			parent = rec.Header()
			if parent.Get(aipsdk.HeaderSessionID) == "" || parent.Get(aipsdk.HeaderResumeToken) == "" {
				t.Fatal("missing genuine resume carriers")
			}
		}
	}
	stats := prefixHTTPStats(t, f.gen)
	if stats.VerifiedResumes != 2 || stats.VerifiedItems != 4 {
		t.Fatalf("spill-eligible history did not reach codec resume: %+v", stats)
	}
	if len(f.calls) != 3 || stats.Bytes != 0 || stats.Entries != 0 {
		t.Fatalf("cache close/request cleanup leaked or replayed execution: calls=%d stats=%+v", len(f.calls), stats)
	}
}
