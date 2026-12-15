package openailegacy_test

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
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	chatClockFixedCreatedAt int64 = 1700000000
	chatClockSeedToken            = "clockparity-seedtest-token"
)

type chatClockExec struct {
	calls atomic.Int64
	clock func() time.Time
}

func (e *chatClockExec) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}), nil
}

func (e *chatClockExec) CancelALeg(_ context.Context, req aipapi.ALegCancelRequest) error { return nil }

func (e *chatClockExec) WallClock() func() time.Time { return e.clock }

func chatClockFixedExec() *chatClockExec {
	return &chatClockExec{clock: func() time.Time { return time.Unix(chatClockFixedCreatedAt, 0).UTC() }}
}

func chatClockCall() *aipapi.Call {
	return &aipapi.Call{ID: "call-clock-test", Route: aipapi.RouteIntent{Selector: "stub:gpt-4o"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "clock test"}}}}}
}

func chatClockWrite(t *testing.T, h *openailegacy.Handler, w http.ResponseWriter, call *aipapi.Call, stream bool) error {
	t.Helper()
	spec := h.Spec()
	opts := spec.BuildEncodeOpts(&frontendpipe.Decoded{Call: call, Stream: stream})
	if stream {
		return spec.WriteStream(t.Context(), w, call, chatClockStream(), opts)
	}
	return spec.WriteNonStream(t.Context(), w, call, chatClockStream(), opts)
}

func chatClockStream() aipapi.EventStream {
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "clock-parity"},
		{Kind: aipapi.EventResponseFinished},
	})
}

// createdValues extracts every chat chunk/completion "created" value.
func createdValues(t *testing.T, rec *httptest.ResponseRecorder) []int64 {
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
		raw, ok := v["created"]
		if !ok {
			continue
		}
		f, ok := raw.(float64)
		if !ok {
			t.Fatalf("created is not numeric in %q", fr.Data)
		}
		out = append(out, int64(f))
	}
	return out
}

func TestResponseClockParity_StreamUsesFixedClock(t *testing.T) {
	t.Parallel()
	h := &openailegacy.Handler{Exec: chatClockFixedExec()}
	rc := chatClockCall()
	rec := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	got := createdValues(t, rec)
	if len(got) < 2 {
		t.Fatalf("created samples = %v, want opening and terminal chunks", got)
	}
	for _, ts := range got {
		if ts != chatClockFixedCreatedAt {
			t.Fatalf("stream created = %v, want literal %d", got, chatClockFixedCreatedAt)
		}
	}
}

func TestResponseClockParity_NonStreamUsesFixedClock(t *testing.T) {
	t.Parallel()
	h := &openailegacy.Handler{Exec: chatClockFixedExec()}
	rec := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec, chatClockCall(), false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Created int64 `json:"created"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Created != chatClockFixedCreatedAt {
		t.Fatalf("non-stream created = %d, want literal %d", v.Created, chatClockFixedCreatedAt)
	}
}

func TestResponseClockParity_AdvancingClockSampledOnce(t *testing.T) {
	t.Parallel()
	exec := &chatClockExec{}
	base := int64(1700000000)
	exec.clock = func() time.Time {
		return time.Unix(base+exec.calls.Add(1)-1, 0).UTC()
	}
	h := &openailegacy.Handler{Exec: exec}
	rec := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec, chatClockCall(), true); err != nil {
		t.Fatal(err)
	}
	got := createdValues(t, rec)
	if len(got) < 2 {
		t.Fatalf("created samples = %v, want opening and terminal chunks", got)
	}
	for _, ts := range got {
		if ts != base {
			t.Fatalf("stream created = %v, want single sample %d", got, base)
		}
	}
	if n := exec.calls.Load(); n != 1 {
		t.Fatalf("clock calls = %d, want exactly 1 per response", n)
	}

	exec2 := &chatClockExec{}
	exec2.clock = func() time.Time {
		return time.Unix(base+exec2.calls.Add(1)-1, 0).UTC()
	}
	h2 := &openailegacy.Handler{Exec: exec2}
	rec2 := httptest.NewRecorder()
	if err := chatClockWrite(t, h2, rec2, chatClockCall(), false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Created int64 `json:"created"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Created != base {
		t.Fatalf("non-stream created = %d, want single sample %d", v.Created, base)
	}
	if n := exec2.calls.Load(); n != 1 {
		t.Fatalf("clock calls = %d, want exactly 1 per response", n)
	}
}

func TestResponseClockParity_NilClockUsesSystemTime(t *testing.T) {
	t.Parallel()
	h := &openailegacy.Handler{Exec: &chatClockExec{}}
	before := time.Now().Unix()
	rec := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec, chatClockCall(), true); err != nil {
		t.Fatal(err)
	}
	for _, ts := range createdValues(t, rec) {
		if ts < before || ts > time.Now().Unix() {
			t.Fatalf("nil-clock stream created = %d, outside wall clock window", ts)
		}
	}
	rec2 := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec2, chatClockCall(), false); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Created int64 `json:"created"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Created < before || v.Created > time.Now().Unix() {
		t.Fatalf("nil-clock non-stream created = %d, outside wall clock window", v.Created)
	}
}

func TestResponseClockParity_IdentityCarriersFramingUnchanged(t *testing.T) {
	t.Parallel()
	const wantID = "chatcmpl_injected"
	h := &openailegacy.Handler{Exec: chatClockFixedExec(), ResponseIDSource: func() string { return wantID }}
	rc := chatClockCall()
	rc.Session = aipapi.SessionRef{
		AuthoritativeSessionID: "sess-chat-clock-1",
		ALegID:                 "aleg-chat-clock-1",
		ResumeToken:            "resume-chat-clock-1",
	}
	rec := httptest.NewRecorder()
	if err := chatClockWrite(t, h, rec, rc, true); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"id":"`+wantID+`"`) {
		t.Fatalf("stream lost injected completion id %q", wantID)
	}
	if got := rec.Header().Get(sessionwire.HeaderAuthoritativeSessionID); got != "sess-chat-clock-1" {
		t.Fatalf("session header = %q, want sess-chat-clock-1", got)
	}
	if got := rec.Header().Get(sessionwire.HeaderALegID); got != "aleg-chat-clock-1" {
		t.Fatalf("a-leg header = %q, want aleg-chat-clock-1", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("stream lost [DONE] framing: %q", body)
	}
}
