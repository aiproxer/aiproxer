package openairesponses_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	clockParityFixedCreatedAt int64 = 1700000000
	clockParitySeedToken            = "clockparity-seedtest-token"
)

type clockParityExec struct {
	calls atomic.Int64
	clock func() time.Time
}

func (e *clockParityExec) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}), nil
}

func (e *clockParityExec) CancelALeg(_ context.Context, req aipapi.ALegCancelRequest) error {
	return nil
}

func (e *clockParityExec) WallClock() func() time.Time { return e.clock }

func clockParityFixedExec() *clockParityExec {
	return &clockParityExec{clock: func() time.Time { return time.Unix(clockParityFixedCreatedAt, 0).UTC() }}
}

func clockParityCall() *aipapi.Call {
	return &aipapi.Call{ID: "call-clock-test", Route: aipapi.RouteIntent{Selector: "stub:gpt-4o"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "clock test"}}}}}
}

func clockParityWrite(t *testing.T, h *openairesponses.Handler, w http.ResponseWriter, call *aipapi.Call, stream bool) error {
	t.Helper()
	spec := h.Spec()
	opts := spec.BuildEncodeOpts(&frontendpipe.Decoded{Call: call, Stream: stream})
	if stream {
		return spec.WriteStream(t.Context(), w, call, clockParityStream(), opts)
	}
	return spec.WriteNonStream(t.Context(), w, call, clockParityStream(), opts)
}

func clockParityStream() aipapi.EventStream {
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "clock-parity"},
		{Kind: aipapi.EventResponseFinished},
	})
}

// createdAts extracts every response.created_at value from Responses SSE frames.
func createdAts(t *testing.T, rec *httptest.ResponseRecorder) []int64 {
	t.Helper()
	var out []int64
	for _, fr := range testkit.ParseRecorderSSE(rec) {
		if fr.Data == "" || fr.Data == "[DONE]" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(fr.Data), &v); err != nil {
			t.Fatalf("unmarshal frame %q: %v", fr.Data, err)
		}
		resp, ok := v["response"].(map[string]any)
		if !ok {
			continue
		}
		raw, ok := resp["created_at"]
		if !ok {
			continue
		}
		f, ok := raw.(float64)
		if !ok {
			t.Fatalf("created_at is not numeric in %q", fr.Data)
		}
		out = append(out, int64(f))
	}
	return out
}

func TestResponseClockParity_StreamUsesFixedClock(t *testing.T) {
	t.Parallel()
	h := &openairesponses.Handler{Exec: clockParityFixedExec()}
	rc := clockParityCall()
	rec := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	got := createdAts(t, rec)
	if len(got) < 3 {
		t.Fatalf("created_at samples = %v, want response.created/in_progress/completed", got)
	}
	for _, ts := range got {
		if ts != clockParityFixedCreatedAt {
			t.Fatalf("stream created_at = %v, want literal %d", got, clockParityFixedCreatedAt)
		}
	}
}

func TestResponseClockParity_NonStreamUsesFixedClock(t *testing.T) {
	t.Parallel()
	h := &openairesponses.Handler{Exec: clockParityFixedExec()}
	rc := clockParityCall()
	rec := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec, rc, false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		CreatedAt int64 `json:"created_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.CreatedAt != clockParityFixedCreatedAt {
		t.Fatalf("non-stream created_at = %d, want literal %d", v.CreatedAt, clockParityFixedCreatedAt)
	}
}

func TestResponseClockParity_AdvancingClockSampledOnce(t *testing.T) {
	t.Parallel()
	exec := &clockParityExec{}
	base := int64(1700000000)
	exec.clock = func() time.Time {
		return time.Unix(base+exec.calls.Add(1)-1, 0).UTC()
	}
	h := &openairesponses.Handler{Exec: exec}
	rc := clockParityCall()
	rec := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	got := createdAts(t, rec)
	if len(got) < 3 {
		t.Fatalf("created_at samples = %v, want response.created/in_progress/completed", got)
	}
	for _, ts := range got {
		if ts != base {
			t.Fatalf("stream created_at = %v, want single sample %d", got, base)
		}
	}
	if n := exec.calls.Load(); n != 1 {
		t.Fatalf("clock calls = %d, want exactly 1 per response", n)
	}

	exec2 := &clockParityExec{}
	exec2.clock = func() time.Time {
		return time.Unix(base+exec2.calls.Add(1)-1, 0).UTC()
	}
	h2 := &openairesponses.Handler{Exec: exec2}
	rec2 := httptest.NewRecorder()
	if err := clockParityWrite(t, h2, rec2, clockParityCall(), false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		CreatedAt int64 `json:"created_at"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.CreatedAt != base {
		t.Fatalf("non-stream created_at = %d, want single sample %d", v.CreatedAt, base)
	}
	if n := exec2.calls.Load(); n != 1 {
		t.Fatalf("clock calls = %d, want exactly 1 per response", n)
	}
}

func TestResponseClockParity_NilClockUsesSystemTime(t *testing.T) {
	t.Parallel()
	h := &openairesponses.Handler{Exec: &clockParityExec{}}
	rc := clockParityCall()
	before := time.Now().Unix()
	rec := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	for _, ts := range createdAts(t, rec) {
		if ts < before || ts > time.Now().Unix() {
			t.Fatalf("nil-clock stream created_at = %d, outside wall clock window", ts)
		}
	}
	rec2 := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec2, clockParityCall(), false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		CreatedAt int64 `json:"created_at"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.CreatedAt < before || v.CreatedAt > time.Now().Unix() {
		t.Fatalf("nil-clock non-stream created_at = %d, outside wall clock window", v.CreatedAt)
	}
}

func TestResponseClockParity_OpaqueIdentityAndPreservedCarriers(t *testing.T) {
	t.Parallel()
	h := &openairesponses.Handler{Exec: clockParityFixedExec()}
	rc := clockParityCall()
	rc.Session = aipapi.SessionRef{
		AuthoritativeSessionID: "sess-clock-1",
		ALegID:                 "aleg-clock-1",
		ResumeToken:            "resume-clock-1",
	}
	rec := httptest.NewRecorder()
	if err := clockParityWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	ids := streamResponseIDs(t, body)
	wantID := ids["response.created"]
	assertOpaqueInteractiveID(t, wantID, rc.Session.ALegID, rc.Session.AuthoritativeSessionID)
	if !strings.Contains(body, `"id":"msg_`+wantID+`"`) {
		t.Fatalf("stream lost message ID for response %q", wantID)
	}
	if got := rec.Header().Get(sessionwire.HeaderAuthoritativeSessionID); got != "sess-clock-1" {
		t.Fatalf("session header = %q, want sess-clock-1", got)
	}
	if got := rec.Header().Get(sessionwire.HeaderALegID); got != "aleg-clock-1" {
		t.Fatalf("a-leg header = %q, want aleg-clock-1", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream lost [DONE] framing: %q", body)
	}
}
