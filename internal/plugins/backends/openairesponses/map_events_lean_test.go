package openairesponses

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

func leanResponsesStream(t *testing.T, body string) *responsesStream {
	t.Helper()
	st, ok := newResponsesStream(newLeanResponsesSSESource(io.NopCloser(strings.NewReader(body)), nil), 16, false).(*responsesStream)
	if !ok {
		t.Fatalf("newResponsesStream returned %T, want *responsesStream", newResponsesStream(newLeanResponsesSSESource(nil, nil), 0, false))
	}
	return st
}

func drainResponsesEvents(t *testing.T, es aipapi.EventStream) ([]aipapi.Event, error) {
	t.Helper()
	var events []aipapi.Event
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
}

func eventKinds(events []aipapi.Event) []aipapi.EventKind {
	kinds := make([]aipapi.EventKind, 0, len(events))
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
	}
	return kinds
}

func countKind(events []aipapi.Event, kind aipapi.EventKind) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

const leanCompletedFrame = "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":9,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":11,\"output_tokens\":8,\"output_tokens_details\":{\"reasoning_tokens\":5},\"total_tokens\":19}}}\n\n"

func TestLeanResponsesStream_TextDeltaEscapedUTF8(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"café … \\\"q\\\" \\\\ \\nnext\"}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	var text string
	for _, ev := range events {
		if ev.Kind == aipapi.EventTextDelta {
			text += ev.Delta
		}
	}
	if want := "café … \"q\" \\ \nnext"; text != want {
		t.Fatalf("text delta = %q, want %q", text, want)
	}
}

func TestLeanResponsesStream_HeaderlessTextDeltaUsesTypeScan(t *testing.T) {
	t.Parallel()
	body := "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\ndata: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if countKind(events, aipapi.EventTextDelta) != 1 {
		t.Fatalf("events = %v, want one text delta via type scan", eventKinds(events))
	}
}

func TestLeanResponsesStream_MultiLineDataJoin(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\ndata: \"delta\":\"joined\"}\n\ndata: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	var text string
	for _, ev := range events {
		text += ev.Delta
	}
	if text != "joined" {
		t.Fatalf("text = %q, want %q (multi-line data join)", text, "joined")
	}
}

func TestLeanResponsesStream_ToolCallArgsDeltaItemID(t *testing.T) {
	t.Parallel()
	body := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_fc_1\",\"status\":\"in_progress\",\"name\":\"get_weather\",\"arguments\":\"\"}}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":1,\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"{\\\"city\\\":\"}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":2,\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"\\\"NYC\\\"}\"}\n\n" +
		"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"sequence_number\":3,\"item_id\":\"fc_1\",\"output_index\":0,\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"NYC\\\"}\"}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	var args strings.Builder
	var startedID, startedName string
	for _, ev := range events {
		switch ev.Kind {
		case aipapi.EventToolCallStarted:
			startedID, startedName = ev.ToolCallID, ev.ToolName
		case aipapi.EventToolCallArgsDelta:
			args.WriteString(ev.Delta)
		}
	}
	if startedID != "fc_1" || startedName != "get_weather" {
		t.Fatalf("started = %q/%q, want fc_1/get_weather", startedID, startedName)
	}
	if got := args.String(); got != `{"city":"NYC"}` {
		t.Fatalf("combined args = %q", got)
	}
	if countKind(events, aipapi.EventToolCallFinished) != 1 {
		t.Fatalf("events = %v, want exactly one tool finished", eventKinds(events))
	}
}

func TestLeanResponsesStream_ToolCallArgsDeltaCallIDOnly(t *testing.T) {
	t.Parallel()
	body := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_only\",\"name\":\"get_weather\",\"arguments\":\"\"}}\n\n" +
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":1,\"call_id\":\"call_only\",\"output_index\":0,\"delta\":\"{}\\\"x\\\":1}\"}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	var argID string
	for _, ev := range events {
		if ev.Kind == aipapi.EventToolCallArgsDelta {
			argID = ev.ToolCallID
		}
	}
	if argID != "call_only" {
		t.Fatalf("args delta tool id = %q, want call_only (call_id fallback)", argID)
	}
}

func TestLeanResponsesStream_ReasoningDeltasAssembleExactPart(t *testing.T) {
	t.Parallel()
	body := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":0,\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\"}}\n\n" +
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"sequence_number\":1,\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0,\"delta\":\"SECRET_SUM\"}\n\n" +
		"event: response.reasoning_text.delta\ndata: {\"type\":\"response.reasoning_text.delta\",\"sequence_number\":2,\"item_id\":\"rs_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"SECRET_BODY\"}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":3,\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_1\",\"status\":\"completed\"}}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	var part *aipapi.ReasoningPart
	for _, ev := range events {
		if ev.Kind == aipapi.EventReasoningPart {
			part = ev.Reasoning
		}
	}
	if part == nil {
		t.Fatalf("events = %v, want a reasoning part assembled from lean deltas", eventKinds(events))
	}
	opaque := string(part.Opaque)
	if !strings.Contains(opaque, "SECRET_SUM") || !strings.Contains(opaque, "SECRET_BODY") {
		t.Fatalf("reasoning opaque missing lean-assembled text: %s", opaque)
	}
}

func TestLeanResponsesStream_CompletedFallbackTextAndUsage(t *testing.T) {
	t.Parallel()
	st := leanResponsesStream(t, leanCompletedFrame+"data: [DONE]\n\n")
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if countKind(events, aipapi.EventResponseFinished) != 1 {
		t.Fatalf("events = %v, want exactly one terminal", eventKinds(events))
	}
	var usage *aipapi.Event
	var text string
	for i := range events {
		switch events[i].Kind {
		case aipapi.EventUsageDelta:
			usage = &events[i]
		case aipapi.EventTextDelta:
			text += events[i].Delta
		}
	}
	if text != "hello" {
		t.Fatalf("completed fallback text = %q, want hello", text)
	}
	if usage == nil {
		t.Fatal("no usage event from completed")
	}
	if usage.InputTokens != 11 || usage.OutputTokens != 8 || usage.TotalTokens != 19 {
		t.Fatalf("usage tokens in=%d out=%d total=%d", usage.InputTokens, usage.OutputTokens, usage.TotalTokens)
	}
	if !usage.UsagePresence.InputTokens || !usage.UsagePresence.OutputTokens || !usage.UsagePresence.TotalTokens {
		t.Fatalf("usage presence = %+v", usage.UsagePresence)
	}
	if !strings.Contains(string(usage.RawUsageJSON), "total_tokens") {
		t.Fatalf("RawUsageJSON = %q, want total_tokens retained", usage.RawUsageJSON)
	}
}

func TestLeanResponsesStream_IncompleteTaxonomy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		reason     string
		wantReason string
	}{
		{name: "max_output_tokens folds to length", reason: "max_output_tokens", wantReason: "length"},
		{name: "other reason preserved verbatim", reason: "content_filter", wantReason: "content_filter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":5,\"response\":{\"id\":\"resp_inc\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"incomplete\",\"model\":\"gpt-4o-mini\",\"incomplete_details\":{\"reason\":\"" + tc.reason + "\"},\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"incomplete\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"part\"}]}]}}\n\ndata: [DONE]\n\n"
			st := leanResponsesStream(t, body)
			defer func() { _ = st.Close() }()
			events, err := drainResponsesEvents(t, st)
			if err != io.EOF {
				t.Fatalf("terminating err = %v, want clean EOF", err)
			}
			if countKind(events, aipapi.EventResponseFinished) != 1 {
				t.Fatalf("events = %v, want exactly one terminal", eventKinds(events))
			}
			last := events[len(events)-1]
			if last.ResponseStatus != "incomplete" || last.FinishReason != tc.wantReason {
				t.Fatalf("terminal status=%q reason=%q, want incomplete/%s", last.ResponseStatus, last.FinishReason, tc.wantReason)
			}
		})
	}
}

func TestLeanResponsesStream_HeaderBodyTypeMismatchFallsBackToCold(t *testing.T) {
	t.Parallel()
	// The event header claims a hot delta but the body is a completed
	// payload: dispatch must validate the body type and take the cold path,
	// never swallow the terminal as an empty delta.
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.completed\",\"sequence_number\":9,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1715620000,\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[{\"type\":\"message\",\"id\":\"m1\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"total_tokens\":3}}}\n\ndata: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if countKind(events, aipapi.EventResponseFinished) != 1 || countKind(events, aipapi.EventUsageDelta) != 1 {
		t.Fatalf("events = %v, want completed handled cold (terminal+usage)", eventKinds(events))
	}
}

func TestLeanResponsesStream_ErrorEventType(t *testing.T) {
	t.Parallel()
	body := "event: error\ndata: {\"type\":\"error\",\"code\":\"invalid_request_error\",\"message\":\"bad request\",\"param\":\"\",\"sequence_number\":2}\n\ndata: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF after error event + DONE", err)
	}
	var errEv *aipapi.Event
	for i := range events {
		if events[i].Kind == aipapi.EventError {
			errEv = &events[i]
		}
	}
	if errEv == nil {
		t.Fatalf("events = %v, want EventError", eventKinds(events))
	}
	if errEv.ErrorCode != "invalid_request_error" || errEv.ErrorMessage != "bad request" {
		t.Fatalf("error event = %+v", *errEv)
	}
}

func TestLeanResponsesStream_TopLevelErrorFieldTerminatesSticky(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\n" +
		"data: {\"error\":{\"message\":\"boom\",\"type\":\"server_error\",\"code\":\"x\"}}\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("terminating err = %v, want stream error", err)
	}
	if !strings.Contains(err.Error(), "openai-responses: recv stream") {
		t.Fatalf("terminating err = %v, want openai-responses recv wrap", err)
	}
	if countKind(events, aipapi.EventResponseFinished) != 0 {
		t.Fatalf("events = %v, want no fabricated terminal after stream error", eventKinds(events))
	}
	var text string
	for _, ev := range events {
		text += ev.Delta
	}
	if text != "hi" {
		t.Fatalf("text before error = %q, want hi", text)
	}
	for range 2 {
		if _, err := st.Recv(context.Background()); err == nil || err == io.EOF {
			t.Fatalf("sticky Recv err = %v, want repeated stream error", err)
		}
	}
}

func TestLeanResponsesStream_NullErrorFieldTerminatesLikeSDK(t *testing.T) {
	t.Parallel()
	// ssestream probes the top-level "error" key with gjson Exists(), which
	// is true even for null. Preserve that exactly: the frame terminates as
	// a StreamError instead of decoding as a delta.
	body := "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\",\"error\":null}\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	_, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("terminating err = %v, want StreamError for top-level error:null (SDK parity)", err)
	}
}

func TestLeanResponsesStream_ErrorBeatsMalformedLeanDelta(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":123,\"error\":{\"message\":\"boom\"}}\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	_, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("terminating err = %v, want error", err)
	}
	if _, ok := errors.AsType[*ssestream.StreamError](err); !ok {
		t.Fatalf("terminating err = %T %v, want *ssestream.StreamError in chain (error probe precedence)", err, err)
	}
}

func TestLeanResponsesStream_MalformedJSONStickyNoTerminal(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\n" +
		"data: {broken\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("terminating err = %v, want decode error", err)
	}
	if countKind(events, aipapi.EventResponseFinished) != 0 {
		t.Fatalf("events = %v, want no fabricated terminal", eventKinds(events))
	}
	if _, err := st.Recv(context.Background()); err == nil || err == io.EOF {
		t.Fatalf("sticky Recv err = %v, want repeated decode error", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := st.Recv(context.Background()); err != io.EOF {
		t.Fatalf("Recv after Close = %v, want io.EOF", err)
	}
}

func TestLeanResponsesStream_NonStringDeltaDegradesToColdWithoutAbort(t *testing.T) {
	t.Parallel()
	// A structured (non-string) delta fails lean decode and must degrade to
	// the full SDK union parse. The SDK typed decode passes the raw JSON
	// value through as the delta string, so the stream continues cleanly
	// instead of aborting mid-turn — exactly the pre-lean behavior.
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"delta\":{\"text\":\"obj\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":3,\"delta\":\"bye\"}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF (degraded delta must not abort)", err)
	}
	var text string
	for _, ev := range events {
		text += ev.Delta
	}
	if want := "hi{\"text\":\"obj\"}bye"; text != want {
		t.Fatalf("text = %q, want %q (SDK union raw passthrough for structured delta)", text, want)
	}
}

func TestLeanResponsesStream_PartialEOFDropped(t *testing.T) {
	t.Parallel()
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"lost\"}\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if countKind(events, aipapi.EventTextDelta) != 0 {
		t.Fatalf("events = %v, want partial EOF frame dropped (ssestream parity)", eventKinds(events))
	}
}

func TestLeanResponsesStream_DoneWithoutCompletedNoSyntheticTerminal(t *testing.T) {
	t.Parallel()
	body := "event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"r1\",\"object\":\"response\",\"created_at\":1,\"status\":\"in_progress\",\"model\":\"m\",\"output\":[]}}\n\n" +
		"data: [DONE]\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	events, err := drainResponsesEvents(t, st)
	if err != io.EOF {
		t.Fatalf("terminating err = %v, want clean EOF", err)
	}
	if countKind(events, aipapi.EventResponseFinished) != 0 {
		t.Fatalf("events = %v, want no synthetic terminal on bare EOF/DONE (SDK path parity)", eventKinds(events))
	}
}

func TestLeanResponsesStream_DeferredInitErrorStickyUntilClose(t *testing.T) {
	t.Parallel()
	root := errors.New("root-init")
	st, ok := newResponsesStream(newLeanResponsesSSESource(nil, root), 0, false).(*responsesStream)
	if !ok {
		t.Fatal("newResponsesStream did not return *responsesStream")
	}
	_, err := st.Recv(context.Background())
	if !errors.Is(err, root) || !strings.Contains(err.Error(), "openai-responses: recv stream") {
		t.Fatalf("init err = %v, want wrapped root", err)
	}
	if _, err := st.Recv(context.Background()); !errors.Is(err, root) {
		t.Fatalf("sticky init err = %v, want wrapped root again", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := st.Recv(context.Background()); err != io.EOF {
		t.Fatalf("Recv after Close = %v, want io.EOF", err)
	}
}

func TestLeanResponsesStream_OversizedLineErrorsNotTruncates(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("a", bufio.MaxScanTokenSize<<9+(1<<20))
	body := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + big + "\"}\n\n"
	st := leanResponsesStream(t, body)
	defer func() { _ = st.Close() }()
	_, err := drainResponsesEvents(t, st)
	if err == nil || err == io.EOF {
		t.Fatalf("terminating err = %v, want scanner token-cap error (no silent truncation)", err)
	}
}

type capturedResponsesWireRequest struct {
	method      string
	path        string
	auth        string
	accept      string
	contentType string
	body        string
}

func captureResponsesStreamWire(t *testing.T, buildClient func(srv *httptest.Server) openai.Client, send func(cli openai.Client, params responses.ResponseNewParams)) capturedResponsesWireRequest {
	t.Helper()
	var got capturedResponsesWireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = capturedResponsesWireRequest{
			method:      r.Method,
			path:        r.URL.Path,
			auth:        r.Header.Get("Authorization"),
			accept:      r.Header.Get("Accept"),
			contentType: r.Header.Get("Content-Type"),
			body:        string(body),
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel("gpt-test"),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: []responses.ResponseInputItemUnionParam{
				responses.ResponseInputItemParamOfMessage("hello", responses.EasyInputMessageRoleUser),
			},
		},
	}
	send(buildClient(srv), params)
	return got
}

func drainResponsesText(t *testing.T, es aipapi.ManagedEventStream) string {
	t.Helper()
	defer func() { _ = es.Close() }()
	var text string
	for {
		ev, err := es.Recv(context.Background())
		if err != nil {
			if err != io.EOF {
				t.Fatalf("recv: %v, want clean EOF", err)
			}
			return text
		}
		if ev.Kind == aipapi.EventTextDelta {
			text += ev.Delta
		}
	}
}

func assertResponsesWireMatchesNewStreaming(t *testing.T, buildClient func(srv *httptest.Server) openai.Client, wantAuth string) {
	t.Helper()
	sdkReq := captureResponsesStreamWire(t, buildClient, func(cli openai.Client, params responses.ResponseNewParams) {
		raw := cli.Responses.NewStreaming(context.Background(), params)
		for raw.Next() {
		}
		if err := raw.Err(); err != nil {
			t.Fatalf("sdk stream err = %v", err)
		}
		_ = raw.Close()
	})
	var leanText string
	leanReq := captureResponsesStreamWire(t, buildClient, func(cli openai.Client, params responses.ResponseNewParams) {
		leanText = drainResponsesText(t, ExecuteResponsesStream(context.Background(), cli, params, 16))
	})
	if leanText != "hi" {
		t.Fatalf("text = %q, want hi", leanText)
	}
	if leanReq != sdkReq {
		t.Fatalf("ExecuteResponsesStream wire request mismatch vs SDK NewStreaming:\n lean = %+v\n  sdk = %+v", leanReq, sdkReq)
	}
	if leanReq.auth != wantAuth {
		t.Fatalf("Authorization = %q, want %q", leanReq.auth, wantAuth)
	}
	if !strings.Contains(leanReq.body, `"stream":true`) {
		t.Fatalf("request body %q missing stream flag", leanReq.body)
	}
}

func TestExecuteResponsesStream_MatchesSDKNewStreamingOnWire(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		buildClient func(srv *httptest.Server) openai.Client
		wantAuth    string
	}{
		{
			name: "bearer api key",
			buildClient: func(srv *httptest.Server) openai.Client {
				return openaicred.NewClient(srv.URL, "sk-secret", srv.Client(), new(int))
			},
			wantAuth: "Bearer sk-secret",
		},
		{
			name: "custom authorization header override",
			buildClient: func(srv *httptest.Server) openai.Client {
				return openaicred.NewClientWithOptions(
					srv.URL,
					"sk-secret",
					srv.Client(),
					new(int),
					[]option.RequestOption{option.WithHeader("Authorization", "Custom tok")},
				)
			},
			wantAuth: "Custom tok",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertResponsesWireMatchesNewStreaming(t, tc.buildClient, tc.wantAuth)
		})
	}
}

func TestExecuteResponsesStream_NoAuthMatchesSDKWithAmbientAdminKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_ADMIN_KEY", "sk-admin-should-not-leak")
	assertResponsesWireMatchesNewStreaming(t, func(srv *httptest.Server) openai.Client {
		return openaicred.NewClient(srv.URL, "", srv.Client(), new(int))
	}, "")
}

func TestExecuteResponsesStream_DoesNotMutateCallerOptions(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cli := openaicred.NewClient(srv.URL, "sk-secret", srv.Client(), new(int))
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel("gpt-test"),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: []responses.ResponseInputItemUnionParam{
				responses.ResponseInputItemParamOfMessage("hello", responses.EasyInputMessageRoleUser),
			},
		},
	}
	opts := make([]option.RequestOption, 1, 4)
	opts[0] = option.WithHeader("X-Probe", "1")
	backing := opts[:cap(opts)]
	for range 2 {
		_ = drainResponsesText(t, ExecuteResponsesStream(context.Background(), cli, params, 16, opts...))
	}
	if len(opts) != 1 {
		t.Fatalf("len(opts) = %d, want 1", len(opts))
	}
	if backing[1] != nil {
		t.Fatal("caller options backing array mutated beyond len")
	}
}

func leanFrameKindName(kind leanFrameKind) string {
	switch kind {
	case frameCold:
		return "frameCold"
	case frameTextDelta:
		return "frameTextDelta"
	case frameFunctionArgsDelta:
		return "frameFunctionArgsDelta"
	case frameReasoningSummaryDelta:
		return "frameReasoningSummaryDelta"
	case frameReasoningTextDelta:
		return "frameReasoningTextDelta"
	default:
		return "leanFrameKind(?)"
	}
}

func TestResponsesStreamDecodeFrame_LeanKinds(t *testing.T) {
	t.Parallel()
	const (
		textDeltaData     = `{"type":"response.output_text.delta","sequence_number":1,"item_id":"m1","output_index":0,"content_index":0,"delta":"hi"}`
		functionArgsData  = `{"type":"response.function_call_arguments.delta","sequence_number":2,"item_id":"fc_1","call_id":"call_1","output_index":2,"delta":"{}"}`
		reasoningSummary  = `{"type":"response.reasoning_summary_text.delta","sequence_number":3,"item_id":"rs_1","output_index":1,"summary_index":2,"delta":"sum"}`
		reasoningTextData = `{"type":"response.reasoning_text.delta","sequence_number":4,"item_id":"rs_1","output_index":1,"content_index":3,"delta":"body"}`
		completedData     = `{"type":"response.completed","sequence_number":9,"response":{"id":"resp_1","object":"response","created_at":1715620000,"status":"completed","model":"gpt-4o-mini","output":[]}}`
	)
	cases := []struct {
		name             string
		eventName        string
		data             string
		wantKind         leanFrameKind
		wantDelta        string
		wantItemID       string
		wantCallID       string
		wantOutputIndex  int64
		wantSummaryIndex int64
		wantContentIndex int64
		wantUnionType    string
	}{
		{
			name:      "header dispatch output_text.delta",
			eventName: "response.output_text.delta",
			data:      textDeltaData,
			wantKind:  frameTextDelta,
			wantDelta: "hi",
		},
		{
			name:      "headerless probe output_text.delta",
			eventName: "",
			data:      textDeltaData,
			wantKind:  frameTextDelta,
			wantDelta: "hi",
		},
		{
			name:            "header dispatch function_call_arguments.delta",
			eventName:       "response.function_call_arguments.delta",
			data:            functionArgsData,
			wantKind:        frameFunctionArgsDelta,
			wantDelta:       "{}",
			wantItemID:      "fc_1",
			wantCallID:      "call_1",
			wantOutputIndex: 2,
		},
		{
			name:            "headerless probe function_call_arguments.delta",
			eventName:       "",
			data:            functionArgsData,
			wantKind:        frameFunctionArgsDelta,
			wantDelta:       "{}",
			wantItemID:      "fc_1",
			wantCallID:      "call_1",
			wantOutputIndex: 2,
		},
		{
			name:             "header dispatch reasoning_summary_text.delta",
			eventName:        "response.reasoning_summary_text.delta",
			data:             reasoningSummary,
			wantKind:         frameReasoningSummaryDelta,
			wantDelta:        "sum",
			wantItemID:       "rs_1",
			wantOutputIndex:  1,
			wantSummaryIndex: 2,
		},
		{
			name:             "headerless probe reasoning_summary_text.delta",
			eventName:        "",
			data:             reasoningSummary,
			wantKind:         frameReasoningSummaryDelta,
			wantDelta:        "sum",
			wantItemID:       "rs_1",
			wantOutputIndex:  1,
			wantSummaryIndex: 2,
		},
		{
			name:             "header dispatch reasoning_text.delta",
			eventName:        "response.reasoning_text.delta",
			data:             reasoningTextData,
			wantKind:         frameReasoningTextDelta,
			wantDelta:        "body",
			wantItemID:       "rs_1",
			wantOutputIndex:  1,
			wantContentIndex: 3,
		},
		{
			name:             "headerless probe reasoning_text.delta",
			eventName:        "",
			data:             reasoningTextData,
			wantKind:         frameReasoningTextDelta,
			wantDelta:        "body",
			wantItemID:       "rs_1",
			wantOutputIndex:  1,
			wantContentIndex: 3,
		},
		{
			name:          "echo mismatch hot header over other hot body degrades to cold",
			eventName:     "response.output_text.delta",
			data:          functionArgsData,
			wantKind:      frameCold,
			wantUnionType: "response.function_call_arguments.delta",
		},
		{
			name:          "header claims delta but body completed degrades to cold",
			eventName:     "response.output_text.delta",
			data:          completedData,
			wantKind:      frameCold,
			wantUnionType: "response.completed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := leanResponsesStream(t, "")
			defer func() { _ = st.Close() }()
			frame, err := st.decodeFrame(context.Background(), []byte(tc.data), tc.eventName)
			if err != nil {
				t.Fatalf("decodeFrame err = %v, want kind %s", err, leanFrameKindName(tc.wantKind))
			}
			if frame.kind != tc.wantKind {
				t.Fatalf("kind = %s, want %s (hot branches must prove themselves; cold yields identical events)", leanFrameKindName(frame.kind), leanFrameKindName(tc.wantKind))
			}
			if frame.delta != tc.wantDelta {
				t.Fatalf("delta = %q, want %q", frame.delta, tc.wantDelta)
			}
			if frame.itemID != tc.wantItemID {
				t.Fatalf("itemID = %q, want %q", frame.itemID, tc.wantItemID)
			}
			if frame.callID != tc.wantCallID {
				t.Fatalf("callID = %q, want %q", frame.callID, tc.wantCallID)
			}
			if frame.outputIndex != tc.wantOutputIndex {
				t.Fatalf("outputIndex = %d, want %d", frame.outputIndex, tc.wantOutputIndex)
			}
			if frame.summaryIndex != tc.wantSummaryIndex {
				t.Fatalf("summaryIndex = %d, want %d", frame.summaryIndex, tc.wantSummaryIndex)
			}
			if frame.contentIndex != tc.wantContentIndex {
				t.Fatalf("contentIndex = %d, want %d", frame.contentIndex, tc.wantContentIndex)
			}
			if frame.union.Type != tc.wantUnionType {
				t.Fatalf("union.Type = %q, want %q", frame.union.Type, tc.wantUnionType)
			}
		})
	}
}

type closeTrackingReadCloser struct {
	io.Reader
	closed *atomic.Bool
}

func (c *closeTrackingReadCloser) Close() error {
	c.closed.Store(true)
	return nil
}

func TestExecuteResponsesStream_HTTPErrorDefersStickyErrorAndClosesBody(t *testing.T) {
	t.Parallel()
	payload := `{"error":{"message":"boom","type":"server_error","code":"upstream_boom"}}`
	var bodyClosed atomic.Bool
	cli := openaicred.NewClient("http://upstream.invalid", "sk-secret", &http.Client{Transport: transformationTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:        "500 Internal Server Error",
			StatusCode:    500,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        http.Header{"Content-Type": {"application/json"}},
			Body:          &closeTrackingReadCloser{Reader: strings.NewReader(payload), closed: &bodyClosed},
			ContentLength: int64(len(payload)),
			Request:       req,
		}, nil
	})}, new(int))
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel("gpt-test"),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: []responses.ResponseInputItemUnionParam{
				responses.ResponseInputItemParamOfMessage("hello", responses.EasyInputMessageRoleUser),
			},
		},
	}
	es := ExecuteResponsesStream(context.Background(), cli, params, 16)
	defer func() { _ = es.Close() }()
	if !bodyClosed.Load() {
		t.Fatal("response body not closed by the time ExecuteResponsesStream returns")
	}
	ev, err := es.Recv(context.Background())
	if err == nil || err == io.EOF {
		t.Fatalf("first Recv err = %v, want deferred HTTP 500 error", err)
	}
	if ev.Kind != "" {
		t.Fatalf("first Recv event kind = %q, want no event on deferred error", ev.Kind)
	}
	if !strings.Contains(err.Error(), "openai-responses: recv stream") || !strings.Contains(err.Error(), "500") {
		t.Fatalf("first Recv err = %v, want wrapped 500 error", err)
	}
	firstErr := err.Error()
	ev, err = es.Recv(context.Background())
	if err == nil || err == io.EOF {
		t.Fatalf("second Recv err = %v, want sticky deferred error", err)
	}
	if ev.Kind != "" {
		t.Fatalf("second Recv event kind = %q, want no event on sticky error", ev.Kind)
	}
	if err.Error() != firstErr {
		t.Fatalf("sticky Recv err = %v, want same deferred error %q", err, firstErr)
	}
	if cerr := es.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	if _, err := es.Recv(context.Background()); err != io.EOF {
		t.Fatalf("Recv after Close = %v, want io.EOF", err)
	}
}

func BenchmarkResponsesStreamLeanRecv(b *testing.B) {
	var body bytes.Buffer
	for range 16 {
		body.WriteString("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"0123456789abcdefghij0123456789abcdefghij\"}\n\n")
		body.WriteString("event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":2,\"item_id\":\"fc_1\",\"output_index\":1,\"delta\":\"{\\\"city\\\":\\\"NYC\\\"}\"}\n\n")
	}
	body.WriteString("data: [DONE]\n\n")
	payload := body.Bytes()
	b.ReportAllocs()
	for b.Loop() {
		es := newResponsesStream(newLeanResponsesSSESource(io.NopCloser(bytes.NewReader(payload)), nil), 0, false)
		for {
			_, err := es.Recv(b.Context())
			if err != nil {
				break
			}
		}
		_ = es.Close()
	}
}
